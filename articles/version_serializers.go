package articles

import (
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gothinkster/golang-gin-realworld-example-app/users"
)

func formatVersionTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.999Z")
}

// ArticleVersionResponse is one ledger entry. Both `version` and
// `versionNumber` carry the per-article monotonic number so clients written
// against either naming convention can read it.
type ArticleVersionResponse struct {
	ID            uint                  `json:"id"`
	ArticleID     uint                  `json:"articleId"`
	Version       uint                  `json:"version"`
	VersionNumber uint                  `json:"versionNumber"`
	Title         string                `json:"title"`
	Slug          string                `json:"slug"`
	Description   string                `json:"description"`
	Body          string                `json:"body"`
	TagList       []string              `json:"tagList"`
	Author        users.ProfileResponse `json:"author"`
	AuthorID      uint                  `json:"authorId"`
	Source        string                `json:"source"`
	ChangeNote    string                `json:"changeNote"`
	IsCurrent     bool                  `json:"isCurrent"`
	CreatedAt     string                `json:"createdAt"`
	UpdatedAt     string                `json:"updatedAt"`
}

type VersionSerializer struct {
	C              *gin.Context
	Version        ArticleVersionModel
	CurrentVersion uint
}

func (s *VersionSerializer) Response() ArticleVersionResponse {
	profileSerializer := users.ProfileSerializer{C: s.C, UserModel: s.Version.Author.UserModel}
	author := profileSerializer.Response()
	tags := decodeTagSnapshot(s.Version.TagsJSON)
	sort.Strings(tags)
	return ArticleVersionResponse{
		ID:            s.Version.ID,
		ArticleID:     s.Version.ArticleID,
		Version:       s.Version.VersionNumber,
		VersionNumber: s.Version.VersionNumber,
		Title:         s.Version.Title,
		Slug:          s.Version.Slug,
		Description:   s.Version.Description,
		Body:          s.Version.Body,
		TagList:       tags,
		Author:        author,
		AuthorID:      s.Version.AuthorID,
		Source:        s.Version.Source,
		ChangeNote:    s.Version.ChangeNote,
		IsCurrent:     s.CurrentVersion != 0 && s.Version.VersionNumber == s.CurrentVersion,
		CreatedAt:     formatVersionTime(s.Version.CreatedAt),
		UpdatedAt:     formatVersionTime(s.Version.UpdatedAt),
	}
}

type VersionsSerializer struct {
	C              *gin.Context
	Versions       []ArticleVersionModel
	CurrentVersion uint
}

func (s *VersionsSerializer) Response() []ArticleVersionResponse {
	response := make([]ArticleVersionResponse, 0, len(s.Versions))
	for _, version := range s.Versions {
		serializer := VersionSerializer{C: s.C, Version: version, CurrentVersion: s.CurrentVersion}
		response = append(response, serializer.Response())
	}
	return response
}

// ArticleDraftResponse is the author-only staging representation.
type ArticleDraftResponse struct {
	ID          uint                  `json:"id"`
	ArticleID   uint                  `json:"articleId"`
	Slug        string                `json:"slug"`
	Title       string                `json:"title"`
	Description string                `json:"description"`
	Body        string                `json:"body"`
	TagList     []string              `json:"tagList"`
	BaseVersion uint                  `json:"baseVersion"`
	Author      users.ProfileResponse `json:"author"`
	CreatedAt   string                `json:"createdAt"`
	UpdatedAt   string                `json:"updatedAt"`
}

type DraftSerializer struct {
	C     *gin.Context
	Draft ArticleDraftModel
}

func (s *DraftSerializer) Response() ArticleDraftResponse {
	profileSerializer := users.ProfileSerializer{C: s.C, UserModel: s.Draft.Author.UserModel}
	author := profileSerializer.Response()
	tags := decodeTagSnapshot(s.Draft.TagsJSON)
	sort.Strings(tags)
	return ArticleDraftResponse{
		ID:          s.Draft.ID,
		ArticleID:   s.Draft.ArticleID,
		Slug:        s.Draft.Slug,
		Title:       s.Draft.Title,
		Description: s.Draft.Description,
		Body:        s.Draft.Body,
		TagList:     tags,
		BaseVersion: s.Draft.BaseVersion,
		Author:      author,
		CreatedAt:   formatVersionTime(s.Draft.CreatedAt),
		UpdatedAt:   formatVersionTime(s.Draft.UpdatedAt),
	}
}

type DraftsSerializer struct {
	C      *gin.Context
	Drafts []ArticleDraftModel
}

func (s *DraftsSerializer) Response() []ArticleDraftResponse {
	response := make([]ArticleDraftResponse, 0, len(s.Drafts))
	for _, draft := range s.Drafts {
		serializer := DraftSerializer{C: s.C, Draft: draft}
		response = append(response, serializer.Response())
	}
	return response
}
