package articles

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gothinkster/golang-gin-realworld-example-app/common"
	"gorm.io/gorm"
)

// Ledger entry provenance. The ledger is append-only: every publish, legacy
// edit and restore appends a new row; rows are never updated or deleted.
const (
	VersionSourceCreate   = "create"   // first version written together with the article
	VersionSourceEdit     = "edit"     // legacy PUT /api/articles/:slug (no base version)
	VersionSourceSubmit   = "submit"   // guarded submit carrying the editor's base version
	VersionSourceDraft    = "draft"    // submitted straight from a saved draft
	VersionSourceRestore  = "restore"  // republished an older ledger version
	VersionSourceBackfill = "backfill" // baseline for articles written before versioning
)

// ArticleVersionModel is one immutable row of the article version ledger.
// (ArticleID, VersionNumber) has a unique index so two instances committing
// the same next version can never both succeed.
type ArticleVersionModel struct {
	gorm.Model
	ArticleID     uint `gorm:"uniqueIndex:uk_article_version,priority:1;index"`
	VersionNumber uint `gorm:"uniqueIndex:uk_article_version,priority:2"`
	Title         string
	Description   string `gorm:"size:2048"`
	Body          string `gorm:"size:2048"`
	Slug          string
	// TagsJSON is a JSON array snapshot of the tag list at this version.
	TagsJSON   string           `gorm:"type:text"`
	AuthorID   uint             `gorm:"index"`
	Author     ArticleUserModel `gorm:"ForeignKey:AuthorID"`
	Source     string
	ChangeNote string
}

// ArticleDraftModel is the private, server-side staging area of an author.
// There is at most one draft per (article, author); drafts never touch the
// published article body or the ledger until a submit succeeds. Because the
// draft lives in the shared database it survives process restarts and is
// visible from any machine the author logs in on.
type ArticleDraftModel struct {
	gorm.Model
	ArticleID   uint   `gorm:"uniqueIndex:uk_article_draft_author,priority:1;index"`
	AuthorID    uint   `gorm:"uniqueIndex:uk_article_draft_author,priority:2;index"`
	Slug        string // denormalized article slug so the draft box stays usable if the article is removed
	Title       string
	Description string `gorm:"size:2048"`
	Body        string `gorm:"size:2048"`
	TagsJSON    string `gorm:"type:text"`
	// BaseVersion is the ledger version the editor had open when the draft
	// was last saved; it drives the optimistic check on submit.
	BaseVersion uint
	Author      ArticleUserModel `gorm:"ForeignKey:AuthorID"`
}

// VersionConflictError reports a lost update: the client submitted against a
// base version that is no longer current. CurrentVersion is the version the
// author should re-open before merging.
type VersionConflictError struct {
	ArticleID      uint
	BaseVersion    uint
	CurrentVersion uint
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("version conflict: base version %d is stale, current version is %d (article %d)",
		e.BaseVersion, e.CurrentVersion, e.ArticleID)
}

// ArticleContent is the full editable snapshot carried by a version.
// TagList nil means "leave the existing tag set untouched"; a non-nil slice
// (including an empty one) replaces it.
type ArticleContent struct {
	Title       string
	Description string
	Body        string
	TagList     []string
}

// PublishInput parameterizes the transactional append-and-replace operation.
type PublishInput struct {
	ArticleID   uint
	Content     ArticleContent
	Slug        string // final slug; empty keeps the article's current slug
	Source      string
	ChangeNote  string
	ActorUserID uint // ArticleUserModel.ID of the acting author
	// BaseVersion non-nil enables optimistic concurrency: the publish is
	// rejected with *VersionConflictError unless the ledger pointer still
	// equals it. Nil is the unconditional path used by the legacy edit API
	// and by explicit restores.
	BaseVersion *uint
	// ClearDraft removes the author's staged draft for the article after a
	// successful submit (the draft has been consumed into the ledger).
	ClearDraft    bool
	DraftAuthorID uint
}

// PublishResult returns the refreshed published article (with preloads) and
// the newly appended ledger row.
type PublishResult struct {
	Article ArticleModel
	Version ArticleVersionModel
}

func encodeTagSnapshot(tags []string) string {
	if tags == nil {
		tags = []string{}
	}
	raw, err := json.Marshal(tags)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func decodeTagSnapshot(raw string) []string {
	tags := []string{}
	if strings.TrimSpace(raw) == "" {
		return tags
	}
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		return []string{}
	}
	if tags == nil {
		return []string{}
	}
	return tags
}

func baseVersionOrZero(base *uint) uint {
	if base == nil {
		return 0
	}
	return *base
}

// isSQLiteBusy detects lock contention from the SQLite driver so the
// unconditional publish path can wait and retry instead of surfacing a
// spurious failure under concurrent instance submissions.
func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

// PublishArticleVersion appends exactly one ledger version and replaces the
// article's published body atomically. The version-number unique index plus
// the CAS update on current_version guarantee that concurrent submissions
// (even across separate service instances sharing the database) produce at
// most one successful commit per next version.
func PublishArticleVersion(in PublishInput) (*PublishResult, error) {
	var lastErr error
	// Transient SQLite lock contention (e.g. WAL snapshot promotion under a
	// burst of concurrent writers) is retried on every path: the next
	// attempt re-reads the ledger pointer, so a guarded request that lost the
	// race then fails the base check and is reported as a 409 conflict.
	// Logical version conflicts are returned immediately on the guarded path
	// so the caller is told the current version and can re-base; the
	// unconditional path (legacy PUT / restore) retries the whole publish.
	maxAttempts := 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		result, err := publishArticleVersionOnce(in)
		if err == nil {
			return result, nil
		}
		var conflict *VersionConflictError
		if errors.As(err, &conflict) {
			if in.BaseVersion != nil {
				return nil, err
			}
			lastErr = err
		} else if isSQLiteBusy(err) {
			lastErr = err
		} else if errors.Is(err, gorm.ErrDuplicatedKey) {
			if in.BaseVersion != nil {
				return nil, err
			}
			lastErr = err
		} else {
			return nil, err
		}
		if attempt < maxAttempts-1 {
			time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
		}
	}
	return nil, lastErr
}

func publishArticleVersionOnce(in PublishInput) (*PublishResult, error) {
	db := common.GetDB()
	var createdVersion ArticleVersionModel

	// Resolve tag catalog rows before opening the write transaction.
	// buildTagModels may INSERT missing tags on a separate pooled connection;
	// doing that while this transaction holds the SQLite write lock would
	// block against the busy timeout and deadlock the publish.
	var replacementTags []TagModel
	if in.Content.TagList != nil {
		tagModels, tagErr := buildTagModels(in.Content.TagList)
		if tagErr != nil {
			return nil, tagErr
		}
		replacementTags = tagModels
	}

	err := db.Transaction(func(tx *gorm.DB) error {
		var article ArticleModel
		if err := tx.First(&article, in.ArticleID).Error; err != nil {
			return err
		}

		currentVersion := article.CurrentVersion
		if in.BaseVersion != nil && *in.BaseVersion != currentVersion {
			return &VersionConflictError{
				ArticleID:      article.ID,
				BaseVersion:    *in.BaseVersion,
				CurrentVersion: currentVersion,
			}
		}

		nextVersion := currentVersion + 1
		slug := in.Slug
		if slug == "" {
			slug = article.Slug
		}

		tagNames, err := resolveSnapshotTags(tx, article, in.Content.TagList)
		if err != nil {
			return err
		}

		version := ArticleVersionModel{
			ArticleID:     article.ID,
			VersionNumber: nextVersion,
			Title:         in.Content.Title,
			Description:   in.Content.Description,
			Body:          in.Content.Body,
			Slug:          slug,
			TagsJSON:      encodeTagSnapshot(tagNames),
			AuthorID:      in.ActorUserID,
			Source:        in.Source,
			ChangeNote:    in.ChangeNote,
		}
		if err := tx.Create(&version).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return &VersionConflictError{
					ArticleID:      article.ID,
					BaseVersion:    baseVersionOrZero(in.BaseVersion),
					CurrentVersion: currentVersion,
				}
			}
			return err
		}
		createdVersion = version

		// CAS on the ledger pointer: only the transaction that still owns
		// current_version may advance it. RowsAffected == 0 means a concurrent
		// commit already moved the pointer.
		updates := map[string]interface{}{
			"title":           in.Content.Title,
			"description":     in.Content.Description,
			"body":            in.Content.Body,
			"slug":            slug,
			"current_version": nextVersion,
			"updated_at":      time.Now().UTC(),
		}
		res := tx.Model(&ArticleModel{}).
			Where("id = ? AND current_version = ?", article.ID, currentVersion).
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return &VersionConflictError{
				ArticleID:      article.ID,
				BaseVersion:    baseVersionOrZero(in.BaseVersion),
				CurrentVersion: currentVersion,
			}
		}

		if in.Content.TagList != nil {
			if replaceErr := tx.Model(&article).
				Association("Tags").Replace(&replacementTags); replaceErr != nil {
				return replaceErr
			}
		}

		if in.ClearDraft && in.DraftAuthorID != 0 {
			if deleteErr := tx.Where("article_id = ? AND author_id = ?", article.ID, in.DraftAuthorID).
				Delete(&ArticleDraftModel{}).Error; deleteErr != nil {
				return deleteErr
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	var freshArticle ArticleModel
	if err := db.Preload("Author.UserModel").Preload("Tags").First(&freshArticle, in.ArticleID).Error; err != nil {
		return nil, err
	}
	var freshVersion ArticleVersionModel
	if err := db.Preload("Author.UserModel").First(&freshVersion, createdVersion.ID).Error; err != nil {
		return nil, err
	}
	return &PublishResult{Article: freshArticle, Version: freshVersion}, nil
}

// resolveSnapshotTags returns the tag names to store in a version snapshot.
// A nil requested list preserves the article's current tag set; a non-nil
// list is used verbatim (and later persisted on the article association).
func resolveSnapshotTags(tx *gorm.DB, article ArticleModel, requested []string) ([]string, error) {
	if requested != nil {
		return append([]string{}, requested...), nil
	}
	var existing []TagModel
	if err := tx.Model(&article).Association("Tags").Find(&existing); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(existing))
	for _, tag := range existing {
		names = append(names, tag.Tag)
	}
	return names, nil
}

// RecordInitialVersion writes ledger version 1 for an article created through
// the new API. Creation of the article and its first ledger row are kept in
// one transaction so every article has a ledger starting point.
func RecordInitialVersion(article *ArticleModel, tagNames []string) error {
	db := common.GetDB()
	return db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&ArticleVersionModel{}).Where("article_id = ?", article.ID).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return nil
		}
		version := ArticleVersionModel{
			ArticleID:     article.ID,
			VersionNumber: 1,
			Title:         article.Title,
			Description:   article.Description,
			Body:          article.Body,
			Slug:          article.Slug,
			TagsJSON:      encodeTagSnapshot(tagNames),
			AuthorID:      article.AuthorID,
			Source:        VersionSourceCreate,
		}
		if err := tx.Create(&version).Error; err != nil {
			return err
		}
		if err := tx.Model(&ArticleModel{}).Where("id = ?", article.ID).
			Update("current_version", 1).Error; err != nil {
			return err
		}
		article.CurrentVersion = 1
		return nil
	})
}

// BackfillArticleVersions gives every article that predates the ledger a
// single baseline version built from its current published body. It is
// idempotent: articles that already have ledger rows are skipped (and their
// pointer is repaired if needed), so repeated restarts/migrations never
// duplicate history.
func BackfillArticleVersions(db *gorm.DB) error {
	var articles []ArticleModel
	if err := db.Unscoped().Find(&articles).Error; err != nil {
		return err
	}

	for i := range articles {
		article := articles[i]

		var versionCount int64
		if err := db.Model(&ArticleVersionModel{}).
			Where("article_id = ?", article.ID).Count(&versionCount).Error; err != nil {
			return err
		}
		if versionCount > 0 {
			var latest ArticleVersionModel
			if err := db.Where("article_id = ?", article.ID).
				Order("version_number DESC").First(&latest).Error; err == nil {
				if err := db.Model(&ArticleModel{}).
					Where("id = ? AND current_version < ?", article.ID, latest.VersionNumber).
					Update("current_version", latest.VersionNumber).Error; err != nil {
					log.Printf("articles backfill: repair pointer for article %d: %v", article.ID, err)
				}
			}
			continue
		}

		var tagged ArticleModel
		if err := db.Unscoped().Preload("Tags").First(&tagged, article.ID).Error; err != nil {
			log.Printf("articles backfill: load tags for article %d: %v", article.ID, err)
		}
		tagNames := make([]string, 0, len(tagged.Tags))
		for _, tag := range tagged.Tags {
			tagNames = append(tagNames, tag.Tag)
		}

		baseline := ArticleVersionModel{
			Model: gorm.Model{
				CreatedAt: article.CreatedAt,
				UpdatedAt: article.UpdatedAt,
			},
			ArticleID:     article.ID,
			VersionNumber: 1,
			Title:         article.Title,
			Description:   article.Description,
			Body:          article.Body,
			Slug:          article.Slug,
			TagsJSON:      encodeTagSnapshot(tagNames),
			AuthorID:      article.AuthorID,
			Source:        VersionSourceBackfill,
			ChangeNote:    "Baseline version recorded when version history was introduced.",
		}
		if err := db.Create(&baseline).Error; err != nil {
			log.Printf("articles backfill: create baseline for article %d: %v", article.ID, err)
			continue
		}
		if err := db.Model(&ArticleModel{}).Where("id = ?", article.ID).
			Update("current_version", 1).Error; err != nil {
			log.Printf("articles backfill: set current_version for article %d: %v", article.ID, err)
		}
	}
	return nil
}

// AutoMigrate brings the article schema (including drafts and the version
// ledger) up to date and runs the legacy-corpus backfill.
func AutoMigrate() {
	db := common.GetDB()
	if err := db.AutoMigrate(
		&ArticleModel{},
		&TagModel{},
		&FavoriteModel{},
		&ArticleUserModel{},
		&CommentModel{},
		&ArticleVersionModel{},
		&ArticleDraftModel{},
	); err != nil {
		log.Printf("articles AutoMigrate: %v", err)
		return
	}
	if err := BackfillArticleVersions(db); err != nil {
		log.Printf("articles AutoMigrate backfill: %v", err)
	}
}

// makeUniqueSlugExcept returns a slug derived from baseSlug that does not
// collide with any article other than excludeID (soft-deleted rows still
// occupy the unique index, hence Unscoped).
func makeUniqueSlugExcept(baseSlug string, excludeID uint) string {
	candidate := baseSlug
	for suffix := 2; ; suffix++ {
		var count int64
		db := common.GetDB()
		db.Unscoped().Model(&ArticleModel{}).
			Where("slug = ? AND id <> ?", candidate, excludeID).Count(&count)
		if count == 0 {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%d", baseSlug, suffix)
	}
}

// resolveEditorSlug picks the slug for a submitted title: keep the current
// slug when the generated base is unchanged, otherwise allocate a fresh
// unique one excluding the article itself.
func resolveEditorSlug(article *ArticleModel, title string) string {
	base := makeSlug(title)
	if base == article.Slug {
		return article.Slug
	}
	return makeUniqueSlugExcept(base, article.ID)
}

// slugAvailable reports whether candidate is free for an article other than
// excludeID.
func slugAvailable(candidate string, excludeID uint) bool {
	var count int64
	common.GetDB().Unscoped().Model(&ArticleModel{}).
		Where("slug = ? AND id <> ?", candidate, excludeID).Count(&count)
	return count == 0
}
