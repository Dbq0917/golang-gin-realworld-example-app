package articles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/gothinkster/golang-gin-realworld-example-app/common"
	"github.com/gothinkster/golang-gin-realworld-example-app/users"
	"gorm.io/gorm"
)

// editorContentInput accepts the editable fields under either the RealWorld
// "article" envelope, a "draft" envelope, or flat at the top level.
type editorContentInput struct {
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	Body            string   `json:"body"`
	TagList         []string `json:"tagList"`
	Tags            []string `json:"tags"`
	BaseVersion     *uint    `json:"baseVersion"`
	ExpectedVersion *uint    `json:"expectedVersion"`
	CurrentVersion  *uint    `json:"currentVersion"`
	Version         *uint    `json:"version"`
}

type editorEnvelope struct {
	Article              *editorContentInput `json:"article"`
	Draft                *editorContentInput `json:"draft"`
	editorContentInput                       // flat top-level content + version aliases
	BaseVersionSnake     *uint               `json:"base_version"`
	ExpectedVersionSnake *uint               `json:"expected_version"`
	CurrentVersionSnake  *uint               `json:"current_version"`
}

// decodeEditorPayload extracts article content and the client's open version.
// The version marker is accepted under every conventional name and may live
// at the top level or inside the content envelope.
func decodeEditorPayload(c *gin.Context) (ArticleContent, *uint, error) {
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return ArticleContent{}, nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return ArticleContent{}, nil, nil
	}
	var envelope editorEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return ArticleContent{}, nil, err
	}

	source := envelope.Article
	if source == nil {
		source = envelope.Draft
	}
	if source == nil {
		source = &envelope.editorContentInput
	}

	tagList := source.TagList
	if tagList == nil {
		tagList = source.Tags
	}
	content := ArticleContent{
		Title:       source.Title,
		Description: source.Description,
		Body:        source.Body,
		TagList:     tagList,
	}

	versionCandidates := []*uint{
		source.BaseVersion,
		source.ExpectedVersion,
		source.CurrentVersion,
		source.Version,
		envelope.editorContentInput.BaseVersion,
		envelope.editorContentInput.ExpectedVersion,
		envelope.editorContentInput.CurrentVersion,
		envelope.editorContentInput.Version,
		envelope.BaseVersionSnake,
		envelope.ExpectedVersionSnake,
		envelope.CurrentVersionSnake,
	}
	var baseVersion *uint
	for _, candidate := range versionCandidates {
		if candidate != nil {
			baseVersion = candidate
			break
		}
	}
	return content, baseVersion, nil
}

// validateSubmitContent enforces the same content rules as article creation
// for a full version submit.
func validateSubmitContent(content ArticleContent) common.CommonError {
	errs := common.CommonError{Errors: map[string][]string{}}
	add := func(field, message string) {
		errs.Errors[field] = append(errs.Errors[field], message)
	}
	if content.Title == "" {
		add("title", "can't be blank")
	} else if len(content.Title) < 4 {
		add("title", "is too short (minimum is 4 characters)")
	}
	if content.Description == "" {
		add("description", "can't be blank")
	} else if len(content.Description) > 2048 {
		add("description", "is too long (maximum is 2048 characters)")
	}
	if content.Body == "" {
		add("body", "can't be blank")
	} else if len(content.Body) > 2048 {
		add("body", "is too long (maximum is 2048 characters)")
	}
	return errs
}

// validateDraftContent only caps field sizes; a draft may hold a partial,
// work-in-progress snapshot (including empty fields).
func validateDraftContent(content ArticleContent) common.CommonError {
	errs := common.CommonError{Errors: map[string][]string{}}
	add := func(field, message string) {
		errs.Errors[field] = append(errs.Errors[field], message)
	}
	if len(content.Description) > 2048 {
		add("description", "is too long (maximum is 2048 characters)")
	}
	if len(content.Body) > 2048 {
		add("body", "is too long (maximum is 2048 characters)")
	}
	return errs
}

// loadAuthorizedArticle loads the article for :slug and verifies the
// authenticated user is its author. On failure it writes the error response
// and returns ok=false.
func loadAuthorizedArticle(c *gin.Context, slug string) (*ArticleModel, ArticleUserModel, bool) {
	article, err := FindOneArticle(&ArticleModel{Slug: slug})
	if err != nil {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("article", "not found"))
		return nil, ArticleUserModel{}, false
	}
	myUserModel := c.MustGet("my_user_model").(users.UserModel)
	articleUserModel := GetArticleUserModel(myUserModel)
	if article.AuthorID != articleUserModel.ID {
		c.JSON(http.StatusForbidden, common.NewErrorMessage("article", "forbidden"))
		return nil, articleUserModel, false
	}
	return &article, articleUserModel, true
}

func respondPublishConflict(c *gin.Context, conflict *VersionConflictError) {
	body := gin.H{
		"errors": gin.H{
			"baseVersion": []string{fmt.Sprintf(
				"version conflict: the version you opened is %d, but the article is currently at version %d. Please reload the latest version and merge your changes.",
				conflict.BaseVersion, conflict.CurrentVersion)},
		},
		"currentVersion": conflict.CurrentVersion,
		"version":        conflict.CurrentVersion,
	}
	var current ArticleModel
	if err := common.GetDB().Preload("Author.UserModel").Preload("Tags").
		First(&current, conflict.ArticleID).Error; err == nil {
		articleSerializer := ArticleSerializer{C: c, ArticleModel: current}
		body["article"] = articleSerializer.Response()
	}
	c.JSON(http.StatusConflict, body)
}

func respondPublishError(c *gin.Context, err error) {
	var conflict *VersionConflictError
	if errors.As(err, &conflict) {
		respondPublishConflict(c, conflict)
		return
	}
	c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
}

func respondPublishSuccess(c *gin.Context, result *PublishResult) {
	articleSerializer := ArticleSerializer{C: c, ArticleModel: result.Article}
	versionSerializer := VersionSerializer{C: c, Version: result.Version, CurrentVersion: result.Version.VersionNumber}
	c.JSON(http.StatusOK, gin.H{
		"article": articleSerializer.Response(),
		"version": versionSerializer.Response(),
	})
}

// ArticleDraftSave handles PUT/POST /api/articles/:slug/draft. It upserts
// the author's private draft without touching the published article.
func ArticleDraftSave(c *gin.Context) {
	slug := c.Param("slug")
	article, articleUserModel, ok := loadAuthorizedArticle(c, slug)
	if !ok {
		return
	}
	content, baseVersion, err := decodeEditorPayload(c)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewErrorMessage("body", "is invalid"))
		return
	}
	if validationErrs := validateDraftContent(content); len(validationErrs.Errors) > 0 {
		c.JSON(http.StatusUnprocessableEntity, validationErrs)
		return
	}

	db := common.GetDB()
	var draft ArticleDraftModel
	findErr := db.Where("article_id = ? AND author_id = ?", article.ID, articleUserModel.ID).First(&draft).Error
	if errors.Is(findErr, gorm.ErrRecordNotFound) {
		draft = ArticleDraftModel{
			ArticleID:   article.ID,
			AuthorID:    articleUserModel.ID,
			Slug:        article.Slug,
			Title:       content.Title,
			Description: content.Description,
			Body:        content.Body,
			TagsJSON:    encodeTagSnapshot(content.TagList),
			BaseVersion: baseVersionOrZero(baseVersion),
		}
		if createErr := db.Create(&draft).Error; createErr != nil {
			if !errors.Is(createErr, gorm.ErrDuplicatedKey) {
				c.JSON(http.StatusUnprocessableEntity, common.NewError("database", createErr))
				return
			}
			if reloadErr := db.Where("article_id = ? AND author_id = ?", article.ID, articleUserModel.ID).
				First(&draft).Error; reloadErr != nil {
				c.JSON(http.StatusUnprocessableEntity, common.NewError("database", createErr))
				return
			}
			if updateErr := applyDraftUpdates(db, &draft, content, baseVersion); updateErr != nil {
				c.JSON(http.StatusUnprocessableEntity, common.NewError("database", updateErr))
				return
			}
		}
	} else if findErr != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewError("database", findErr))
		return
	} else {
		if updateErr := applyDraftUpdates(db, &draft, content, baseVersion); updateErr != nil {
			c.JSON(http.StatusUnprocessableEntity, common.NewError("database", updateErr))
			return
		}
	}

	var fresh ArticleDraftModel
	if err := db.Preload("Author.UserModel").First(&fresh, draft.ID).Error; err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
		return
	}
	draftSerializer := DraftSerializer{C: c, Draft: fresh}
	c.JSON(http.StatusOK, gin.H{"draft": draftSerializer.Response()})
}

// applyDraftUpdates persists the mutable draft fields and keeps the in-memory
// row in sync. A nil tag list means
// the payload did not mention tags and the stored snapshot is preserved; a
// non-nil list (including empty) replaces it. The base version is only
// moved when the client supplied one.
func applyDraftUpdates(db *gorm.DB, draft *ArticleDraftModel, content ArticleContent, baseVersion *uint) error {
	updates := map[string]interface{}{
		"slug":        draft.Slug,
		"title":       content.Title,
		"description": content.Description,
		"body":        content.Body,
	}
	if content.TagList != nil {
		updates["tags_json"] = encodeTagSnapshot(content.TagList)
	}
	if baseVersion != nil {
		updates["base_version"] = *baseVersion
		draft.BaseVersion = *baseVersion
	}
	if err := db.Model(draft).Updates(updates).Error; err != nil {
		return err
	}
	draft.Title = content.Title
	draft.Description = content.Description
	draft.Body = content.Body
	if content.TagList != nil {
		draft.TagsJSON = encodeTagSnapshot(content.TagList)
	}
	return nil
}

// ArticleDraftGet returns the author's draft for one article.
func ArticleDraftGet(c *gin.Context) {
	slug := c.Param("slug")
	article, articleUserModel, ok := loadAuthorizedArticle(c, slug)
	if !ok {
		return
	}
	var draft ArticleDraftModel
	err := common.GetDB().Preload("Author.UserModel").
		Where("article_id = ? AND author_id = ?", article.ID, articleUserModel.ID).
		First(&draft).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("draft", "not found"))
		return
	}
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
		return
	}
	draftSerializer := DraftSerializer{C: c, Draft: draft}
	c.JSON(http.StatusOK, gin.H{"draft": draftSerializer.Response()})
}

// ArticleDraftList lists all drafts owned by the authenticated author.
func ArticleDraftList(c *gin.Context) {
	myUserModel := c.MustGet("my_user_model").(users.UserModel)
	articleUserModel := GetArticleUserModel(myUserModel)
	drafts := make([]ArticleDraftModel, 0)
	if articleUserModel.ID != 0 {
		if err := common.GetDB().Preload("Author.UserModel").
			Where("author_id = ?", articleUserModel.ID).
			Order("updated_at DESC").Find(&drafts).Error; err != nil {
			c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
			return
		}
	}
	draftsSerializer := DraftsSerializer{C: c, Drafts: drafts}
	c.JSON(http.StatusOK, gin.H{
		"drafts":      draftsSerializer.Response(),
		"draftsCount": len(drafts),
	})
}

// ArticleDraftDelete discards the author's draft for an article.
func ArticleDraftDelete(c *gin.Context) {
	slug := c.Param("slug")
	article, articleUserModel, ok := loadAuthorizedArticle(c, slug)
	if !ok {
		return
	}
	err := common.GetDB().
		Where("article_id = ? AND author_id = ?", article.ID, articleUserModel.ID).
		Delete(&ArticleDraftModel{}).Error
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
		return
	}
	c.Status(http.StatusNoContent)
}

// ArticleDraftSubmit publishes the stored draft through the same guarded
// ledger path as an explicit submit. The draft's recorded base version is
// used for the optimistic check; on success the draft is consumed.
func ArticleDraftSubmit(c *gin.Context) {
	slug := c.Param("slug")
	article, articleUserModel, ok := loadAuthorizedArticle(c, slug)
	if !ok {
		return
	}
	var draft ArticleDraftModel
	err := common.GetDB().
		Where("article_id = ? AND author_id = ?", article.ID, articleUserModel.ID).
		First(&draft).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("draft", "not found"))
		return
	}
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
		return
	}

	content := ArticleContent{
		Title:       draft.Title,
		Description: draft.Description,
		Body:        draft.Body,
		TagList:     decodeTagSnapshot(draft.TagsJSON),
	}
	var baseVersion *uint
	if draft.BaseVersion != 0 {
		base := draft.BaseVersion
		baseVersion = &base
	}
	result, err := PublishArticleVersion(PublishInput{
		ArticleID:     article.ID,
		Content:       content,
		Slug:          resolveEditorSlug(article, content.Title),
		Source:        VersionSourceDraft,
		ChangeNote:    "Published from saved draft",
		ActorUserID:   articleUserModel.ID,
		BaseVersion:   baseVersion,
		ClearDraft:    true,
		DraftAuthorID: articleUserModel.ID,
	})
	if err != nil {
		respondPublishError(c, err)
		return
	}
	respondPublishSuccess(c, result)
}

// ArticleVersionSubmit is the guarded submit endpoint. The request carries the
// version the editor opened (baseVersion/expectedVersion/version); a mismatch
// yields 409 with the current ledger version instead of overwriting.
func ArticleVersionSubmit(c *gin.Context) {
	slug := c.Param("slug")
	article, articleUserModel, ok := loadAuthorizedArticle(c, slug)
	if !ok {
		return
	}
	content, baseVersion, err := decodeEditorPayload(c)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewErrorMessage("body", "is invalid"))
		return
	}
	if validationErrs := validateSubmitContent(content); len(validationErrs.Errors) > 0 {
		c.JSON(http.StatusUnprocessableEntity, validationErrs)
		return
	}

	result, err := PublishArticleVersion(PublishInput{
		ArticleID:   article.ID,
		Content:     content,
		Slug:        resolveEditorSlug(article, content.Title),
		Source:      VersionSourceSubmit,
		ActorUserID: articleUserModel.ID,
		BaseVersion: baseVersion,
	})
	if err != nil {
		respondPublishError(c, err)
		return
	}
	respondPublishSuccess(c, result)
}

// ArticleVersionList returns the full append-only ledger for an article,
// oldest version first. Ledger rows are published history, so this read is
// available to anyone who can read the article.
func ArticleVersionList(c *gin.Context) {
	slug := c.Param("slug")
	article, err := FindOneArticle(&ArticleModel{Slug: slug})
	if err != nil {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("article", "not found"))
		return
	}
	versions := make([]ArticleVersionModel, 0)
	if err := common.GetDB().Preload("Author.UserModel").
		Where("article_id = ?", article.ID).
		Order("version_number ASC").Find(&versions).Error; err != nil {
		c.JSON(http.StatusUnprocessableEntity, common.NewError("database", err))
		return
	}
	serializer := VersionsSerializer{C: c, Versions: versions, CurrentVersion: article.CurrentVersion}
	c.JSON(http.StatusOK, gin.H{
		"versions":       serializer.Response(),
		"versionsCount":  len(versions),
		"currentVersion": article.CurrentVersion,
	})
}

// ArticleVersionGet returns one ledger version by its per-article number.
// The special value "latest" resolves to the newest version.
func ArticleVersionGet(c *gin.Context) {
	slug := c.Param("slug")
	article, err := FindOneArticle(&ArticleModel{Slug: slug})
	if err != nil {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("article", "not found"))
		return
	}
	versionNumber, err := parseVersionParam(c.Param("version"))
	if err != nil {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("version", "not found"))
		return
	}
	var version ArticleVersionModel
	query := common.GetDB().Preload("Author.UserModel").
		Where("article_id = ?", article.ID)
	if c.Param("version") == "latest" {
		query = query.Order("version_number DESC")
	} else {
		query = query.Where("version_number = ?", versionNumber)
	}
	if err := query.First(&version).Error; err != nil {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("version", "not found"))
		return
	}
	versionSerializer := VersionSerializer{C: c, Version: version, CurrentVersion: article.CurrentVersion}
	c.JSON(http.StatusOK, gin.H{"version": versionSerializer.Response()})
}

func parseVersionParam(raw string) (uint, error) {
	if raw == "latest" {
		return 0, nil
	}
	parsed, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	return uint(parsed), nil
}

// ArticleVersionRestore republishes a historical version. The old row stays
// in the ledger; restoring appends a brand-new version carrying the old
// content, so no history is ever lost.
func ArticleVersionRestore(c *gin.Context) {
	slug := c.Param("slug")
	article, articleUserModel, ok := loadAuthorizedArticle(c, slug)
	if !ok {
		return
	}
	versionNumber, err := parseVersionParam(c.Param("version"))
	if err != nil || versionNumber == 0 {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("version", "not found"))
		return
	}
	var target ArticleVersionModel
	if err := common.GetDB().Preload("Author.UserModel").
		Where("article_id = ? AND version_number = ?", article.ID, versionNumber).
		First(&target).Error; err != nil {
		c.JSON(http.StatusNotFound, common.NewErrorMessage("version", "not found"))
		return
	}

	content := ArticleContent{
		Title:       target.Title,
		Description: target.Description,
		Body:        target.Body,
		TagList:     decodeTagSnapshot(target.TagsJSON),
	}
	restoreSlug := resolveRestoreSlug(article, &target)
	result, err := PublishArticleVersion(PublishInput{
		ArticleID:   article.ID,
		Content:     content,
		Slug:        restoreSlug,
		Source:      VersionSourceRestore,
		ChangeNote:  fmt.Sprintf("Restored version %d", target.VersionNumber),
		ActorUserID: articleUserModel.ID,
		BaseVersion: nil,
	})
	if err != nil {
		respondPublishError(c, err)
		return
	}
	respondPublishSuccess(c, result)
}

// resolveRestoreSlug prefers the slug the historical version used when it is
// still free; otherwise it allocates a fresh unique slug from the title.
func resolveRestoreSlug(article *ArticleModel, target *ArticleVersionModel) string {
	if target.Slug != "" && target.Slug != article.Slug && slugAvailable(target.Slug, article.ID) {
		return target.Slug
	}
	return resolveEditorSlug(article, target.Title)
}
