package articles

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gothinkster/golang-gin-realworld-example-app/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func verDo(t *testing.T, r *gin.Engine, method, path, body string, userID uint) *httptest.ResponseRecorder {
	t.Helper()
	req, err := http.NewRequest(method, path, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if userID != 0 {
		common.HeaderTokenMock(req, userID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// verCreateArticle creates an article through the public API and returns its
// slug and the ledger version the create path recorded (always 1).
func verCreateArticle(t *testing.T, r *gin.Engine, userID uint, title string) (string, uint) {
	t.Helper()
	body := fmt.Sprintf(`{"article":{"title":%q,"description":"test description","body":"initial body","tagList":["seedtag"]}}`, title)
	w := verDo(t, r, http.MethodPost, "/api/articles", body, userID)
	require.Equal(t, http.StatusCreated, w.Code, "create article: %s", w.Body.String())
	var resp struct {
		Article struct {
			Slug           string `json:"slug"`
			CurrentVersion uint   `json:"currentVersion"`
		} `json:"article"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Article.Slug)
	return resp.Article.Slug, resp.Article.CurrentVersion
}

type verListResponse struct {
	Versions []ArticleVersionResponse `json:"versions"`
	Count    int                      `json:"versionsCount"`
	Current  uint                     `json:"currentVersion"`
}

func verFetchVersions(t *testing.T, r *gin.Engine, slug string) verListResponse {
	t.Helper()
	w := verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/versions", "", 0)
	require.Equal(t, http.StatusOK, w.Code, "list versions: %s", w.Body.String())
	var resp verListResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp
}

// Drafts are private to the author: save/read/list never touch the published
// article, and other users or anonymous callers are rejected.
func TestVersioningDraftLifecycleAndPrivacy(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	other := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Draft Life %d", suffix)
	slug, current := verCreateArticle(t, r, author.ID, title)
	require.Equal(t, uint(1), current)

	draftPayload := fmt.Sprintf(
		`{"article":{"title":%q,"description":"draft desc","body":"draft body bytes","tagList":["drafttag%d"]},"baseVersion":1}`,
		title, suffix)
	w := verDo(t, r, http.MethodPut, "/api/articles/"+slug+"/draft", draftPayload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "save draft: %s", w.Body.String())
	var saved struct {
		Draft ArticleDraftResponse `json:"draft"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &saved))
	assert.Equal(t, "draft body bytes", saved.Draft.Body)
	assert.Equal(t, uint(1), saved.Draft.BaseVersion)
	assert.Contains(t, saved.Draft.TagList, fmt.Sprintf("drafttag%d", suffix))
	assert.Equal(t, author.Username, saved.Draft.Author.Username)

	// The preview/read endpoint and its alias return the staged draft.
	for _, path := range []string{"/draft", "/draft/preview"} {
		w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+path, "", author.ID)
		require.Equal(t, http.StatusOK, w.Code, "get draft %s: %s", path, w.Body.String())
		assert.Contains(t, w.Body.String(), "draft body bytes")
	}

	// The author's draft box lists the draft.
	w = verDo(t, r, http.MethodGet, "/api/articles/drafts", "", author.ID)
	require.Equal(t, http.StatusOK, w.Code)
	var box struct {
		Drafts []ArticleDraftResponse `json:"drafts"`
		Count  int                    `json:"draftsCount"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &box))
	require.Equal(t, 1, box.Count)
	assert.Equal(t, slug, box.Drafts[0].Slug)

	// The published article is untouched and the draft is not public.
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug, "", 0)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"body":"initial body"`)
	assert.NotContains(t, w.Body.String(), "draft body bytes")

	// Another authenticated user cannot read or write the author's draft.
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/draft", "", other.ID)
	assert.Equal(t, http.StatusForbidden, w.Code)
	w = verDo(t, r, http.MethodPut, "/api/articles/"+slug+"/draft", draftPayload, other.ID)
	assert.Equal(t, http.StatusForbidden, w.Code)
	w = verDo(t, r, http.MethodDelete, "/api/articles/"+slug+"/draft", "", other.ID)
	assert.Equal(t, http.StatusForbidden, w.Code)

	// Anonymous access is rejected by the strict auth chain.
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/draft", "", 0)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// Updating the draft replaces the staged copy (upsert, no duplicates).
	updatedPayload := fmt.Sprintf(
		`{"draft":{"title":%q,"description":"draft desc 2","body":"draft body updated","tagList":[]},"baseVersion":1}`,
		title)
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/draft", updatedPayload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "update draft: %s", w.Body.String())
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/draft", "", author.ID)
	assert.Contains(t, w.Body.String(), "draft body updated")
	assert.Contains(t, w.Body.String(), `"tagList":[]`)

	w = verDo(t, r, http.MethodGet, "/api/articles/drafts", "", author.ID)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &box))
	assert.Equal(t, 1, box.Count, "draft upsert must not create a second row")

	// Discarding the draft removes it.
	w = verDo(t, r, http.MethodDelete, "/api/articles/"+slug+"/draft", "", author.ID)
	assert.Equal(t, http.StatusNoContent, w.Code)
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/draft", "", author.ID)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// A guarded submit appends a version only when the base version matches;
// a stale base is rejected with 409 and the current version number, and the
// published body is never overwritten.
func TestVersioningSubmitConflictAndLedger(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Submit Guard %d", suffix)
	slug, _ := verCreateArticle(t, r, author.ID, title)

	submit := func(base uint, body string) *httptest.ResponseRecorder {
		payload := fmt.Sprintf(
			`{"article":{"title":%q,"description":"d","body":%q},"baseVersion":%d}`,
			title, body, base)
		return verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions", payload, author.ID)
	}

	w := submit(1, "version-two body")
	require.Equal(t, http.StatusOK, w.Code, "first submit: %s", w.Body.String())
	var okResp struct {
		Article ArticleResponse        `json:"article"`
		Version ArticleVersionResponse `json:"version"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &okResp))
	assert.Equal(t, uint(2), okResp.Article.CurrentVersion)
	assert.Equal(t, uint(2), okResp.Version.Version)
	assert.Equal(t, VersionSourceSubmit, okResp.Version.Source)
	assert.Equal(t, author.Username, okResp.Version.Author.Username)

	// Stale base: rejected, reports the current version, body untouched.
	w = submit(1, "stale overwrite attempt")
	require.Equal(t, http.StatusConflict, w.Code, "stale submit should 409: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"currentVersion":2`)
	assert.Contains(t, w.Body.String(), `"version":2`)
	assert.Contains(t, w.Body.String(), "currently at version 2")

	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug, "", 0)
	assert.Contains(t, w.Body.String(), "version-two body")
	assert.NotContains(t, w.Body.String(), "stale overwrite attempt")

	// Re-basing to the current version succeeds and appends v3.
	w = submit(2, "version-three body")
	require.Equal(t, http.StatusOK, w.Code, "rebased submit: %s", w.Body.String())

	list := verFetchVersions(t, r, slug)
	require.Equal(t, 3, list.Count)
	assert.Equal(t, uint(3), list.Current)
	require.Len(t, list.Versions, 3)
	assert.Equal(t, uint(1), list.Versions[0].Version)
	assert.Equal(t, VersionSourceCreate, list.Versions[0].Source)
	assert.Equal(t, "initial body", list.Versions[0].Body)
	assert.Equal(t, author.Username, list.Versions[0].Author.Username, "v1 must record the creating author")
	assert.Equal(t, uint(2), list.Versions[1].Version)
	assert.Equal(t, VersionSourceSubmit, list.Versions[1].Source)
	assert.Equal(t, "version-two body", list.Versions[1].Body)
	assert.Equal(t, uint(3), list.Versions[2].Version)
	assert.True(t, list.Versions[2].IsCurrent)
	assert.False(t, list.Versions[0].IsCurrent)

	// Single-version fetch and the "latest" shortcut.
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/versions/1", "", 0)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "initial body")
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/versions/latest", "", 0)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"version":3`)
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/versions/99999", "", 0)
	assert.Equal(t, http.StatusNotFound, w.Code)
	w = verDo(t, r, http.MethodGet, "/api/articles/missing-slug-xyz/versions", "", 0)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// Restoring an old version republishes its content as a NEW ledger row; the
// old rows remain in the ledger and keep their original content.
func TestVersioningRestoreAppendsAndKeepsHistory(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	other := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Restore Me %d", suffix)
	slug, _ := verCreateArticle(t, r, author.ID, title)

	submit := func(base uint, body string) {
		payload := fmt.Sprintf(`{"article":{"title":%q,"description":"d","body":%q},"baseVersion":%d}`, title, body, base)
		w := verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions", payload, author.ID)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	submit(1, "second revision")
	submit(2, "third revision")

	w := verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions/1/restore", "", author.ID)
	require.Equal(t, http.StatusOK, w.Code, "restore: %s", w.Body.String())
	var resp struct {
		Article ArticleResponse        `json:"article"`
		Version ArticleVersionResponse `json:"version"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "initial body", resp.Article.Body)
	assert.Equal(t, uint(4), resp.Article.CurrentVersion)
	assert.Equal(t, VersionSourceRestore, resp.Version.Source)
	assert.Equal(t, uint(4), resp.Version.Version)
	assert.Contains(t, resp.Version.ChangeNote, "version 1")

	// The ledger still holds every row; v1 is unchanged.
	list := verFetchVersions(t, r, slug)
	require.Equal(t, 4, list.Count)
	assert.Equal(t, "initial body", list.Versions[0].Body)
	assert.Equal(t, VersionSourceCreate, list.Versions[0].Source)
	assert.Equal(t, "third revision", list.Versions[2].Body)
	assert.Equal(t, VersionSourceRestore, list.Versions[3].Source)
	assert.Equal(t, "initial body", list.Versions[3].Body)

	// The public article now serves the restored content.
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug, "", 0)
	assert.Contains(t, w.Body.String(), `"body":"initial body"`)

	// Only the author may restore; unknown versions 404.
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions/2/restore", "", other.ID)
	assert.Equal(t, http.StatusForbidden, w.Code)
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions/999/restore", "", author.ID)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// Saving a draft and submitting it through /draft/submit closes the loop
// between the draft area and the ledger; the draft is consumed on success.
func TestVersioningDraftSubmitIntegration(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Draft Submit %d", suffix)
	slug, _ := verCreateArticle(t, r, author.ID, title)

	draftPayload := fmt.Sprintf(
		`{"draft":{"title":%q,"description":"d","body":"draft-final-content","tagList":["draftfinal%d"]},"baseVersion":1}`,
		title, suffix)
	w := verDo(t, r, http.MethodPut, "/api/articles/"+slug+"/draft", draftPayload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/draft/submit", "", author.ID)
	require.Equal(t, http.StatusOK, w.Code, "draft submit: %s", w.Body.String())
	var resp struct {
		Article ArticleResponse        `json:"article"`
		Version ArticleVersionResponse `json:"version"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "draft-final-content", resp.Article.Body)
	assert.Equal(t, uint(2), resp.Article.CurrentVersion)
	assert.Equal(t, VersionSourceDraft, resp.Version.Source)
	assert.Contains(t, resp.Article.Tags, fmt.Sprintf("draftfinal%d", suffix))

	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/draft", "", author.ID)
	assert.Equal(t, http.StatusNotFound, w.Code, "successful submit should consume the draft")
	w = verDo(t, r, http.MethodGet, "/api/articles/drafts", "", author.ID)
	var box struct {
		Count int `json:"draftsCount"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &box))
	assert.Equal(t, 0, box.Count)

	// Submitting a missing draft is a 404.
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/draft/submit", "", author.ID)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// The original RealWorld PUT endpoint keeps working and now also records a
// ledger entry, so history stays complete for edits made through the old API.
func TestVersioningLegacyPutStillWorksAndLedgers(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Legacy Edit %d", suffix)
	slug, _ := verCreateArticle(t, r, author.ID, title)

	w := verDo(t, r, http.MethodPut, "/api/articles/"+slug,
		`{"article":{"body":"legacy edited body"}}`, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "legacy PUT: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), "legacy edited body")

	list := verFetchVersions(t, r, slug)
	require.Equal(t, 2, list.Count)
	assert.Equal(t, uint(2), list.Current)
	assert.Equal(t, VersionSourceEdit, list.Versions[1].Source)
	assert.Equal(t, "legacy edited body", list.Versions[1].Body)

	// The guarded path can build on the version the legacy edit advanced to.
	payload := fmt.Sprintf(`{"article":{"title":%q,"description":"d","body":"guarded after legacy"},"baseVersion":2}`, title)
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions", payload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "guarded submit after legacy edit: %s", w.Body.String())

	payloadStale := fmt.Sprintf(`{"article":{"title":%q,"description":"d","body":"stale again"},"baseVersion":2}`, title)
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions", payloadStale, author.ID)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), `"currentVersion":3`)
}

// Articles created before versioning get exactly one baseline version built
// from their current body; running the backfill again changes nothing.
func TestVersioningBackfillLegacyArticles(t *testing.T) {
	suffix := common.RandInt()
	legacyAuthor := createTestUser()
	articleUser := GetArticleUserModel(legacyAuthor)
	legacy := ArticleModel{
		Slug:        fmt.Sprintf("legacy-article-%d", suffix),
		Title:       fmt.Sprintf("Legacy Article %d", suffix),
		Description: "old description",
		Body:        "old body written before the ledger",
		Author:      articleUser,
		AuthorID:    articleUser.ID,
	}
	require.NoError(t, test_db.Create(&legacy).Error)

	require.NoError(t, BackfillArticleVersions(test_db))

	var versions []ArticleVersionModel
	require.NoError(t, test_db.Where("article_id = ?", legacy.ID).
		Order("version_number ASC").Find(&versions).Error)
	require.Len(t, versions, 1)
	baseline := versions[0]
	assert.Equal(t, uint(1), baseline.VersionNumber)
	assert.Equal(t, VersionSourceBackfill, baseline.Source)
	assert.Equal(t, "old body written before the ledger", baseline.Body)
	assert.Equal(t, legacy.Slug, baseline.Slug)
	assert.Equal(t, legacy.AuthorID, baseline.AuthorID)
	assert.Equal(t, legacy.CreatedAt.Unix(), baseline.CreatedAt.Unix(),
		"baseline should be dated at the original article creation")

	var reloaded ArticleModel
	require.NoError(t, test_db.First(&reloaded, legacy.ID).Error)
	assert.Equal(t, uint(1), reloaded.CurrentVersion)

	// Idempotent: a second migration/restart must not append another baseline.
	require.NoError(t, BackfillArticleVersions(test_db))
	var count int64
	require.NoError(t, test_db.Model(&ArticleVersionModel{}).
		Where("article_id = ?", legacy.ID).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// Concurrent guarded submissions carrying the same base version must have
// exactly one winner; every loser gets a conflict and the ledger advances by
// exactly one version per wave.
func TestVersioningConcurrentSubmitOnlyOneSucceeds(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Concurrent Submit %d", suffix)
	slug, baseVersion := verCreateArticle(t, r, author.ID, title)
	require.Equal(t, uint(1), baseVersion)

	runWave := func(waveBase uint, workers int) (success, conflict, other int) {
		codes := make([]int, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				payload := fmt.Sprintf(
					`{"article":{"title":%q,"description":"d","body":"wave-base-%d-worker-%d"},"baseVersion":%d}`,
					title, waveBase, i, waveBase)
				w := verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions", payload, author.ID)
				codes[i] = w.Code
			}(i)
		}
		wg.Wait()
		for _, code := range codes {
			switch code {
			case http.StatusOK:
				success++
			case http.StatusConflict:
				conflict++
			default:
				other++
				t.Errorf("unexpected status %d for concurrent submit", code)
			}
		}
		return
	}

	success, conflict, other := runWave(1, 12)
	assert.Equal(t, 1, success, "exactly one concurrent submit should succeed")
	assert.Equal(t, 11, conflict, "all stale losers should receive 409")
	assert.Equal(t, 0, other, "no lock/server errors should surface")

	list := verFetchVersions(t, r, slug)
	assert.Equal(t, 2, list.Count, "only the winning submit appends one version")
	assert.Equal(t, uint(2), list.Current)

	// A second wave rebased at the new current version behaves the same.
	success, conflict, other = runWave(2, 12)
	assert.Equal(t, 1, success)
	assert.Equal(t, 11, conflict)
	assert.Equal(t, 0, other)

	list = verFetchVersions(t, r, slug)
	assert.Equal(t, 3, list.Count)
	assert.Equal(t, uint(3), list.Current)
}

// The tolerant decoder accepts flat payloads and alternative version field
// names, and the plural/singular/history route aliases all reach the same
// handlers.
func TestVersioningPayloadAndRouteAliases(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Alias Routes %d", suffix)
	slug, _ := verCreateArticle(t, r, author.ID, title)

	// Flat content at top level with expectedVersion. Keep the title equal to
	// the created one so the slug stays stable for the alias-path checks.
	payload := fmt.Sprintf(`{"title":%q,"description":"d","body":"flat alias body","expectedVersion":1}`, title)
	w := verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/versions", payload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "flat payload: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), "flat alias body")

	// Singular /version route with the version marker inside the envelope.
	payload = fmt.Sprintf(`{"article":{"title":%q,"description":"d","body":"singular route body","version":2}}`, title)
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/version", payload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "singular route: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), "singular route body")

	// History list alias and revisions single-version alias.
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/history", "", 0)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"versionsCount":3`)
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/revisions/1", "", 0)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "initial body")

	// Rollback alias restores v1 as a new version.
	w = verDo(t, r, http.MethodPost, "/api/articles/"+slug+"/rollback/1", "", author.ID)
	require.Equal(t, http.StatusOK, w.Code, "rollback alias: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"currentVersion":4`)

	// Plural draft aliases.
	w = verDo(t, r, http.MethodPut, "/api/articles/"+slug+"/drafts",
		`{"article":{"body":"plural draft content"},"baseVersion":4}`, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "plural draft save: %s", w.Body.String())
	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/drafts", "", author.ID)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "plural draft content")
}

// A draft stored in the database survives closing and reopening the database
// (the server-restart / another-machine scenario). This test reopens the same
// test DB file and re-runs migration, then reads the draft through the HTTP
// router against the fresh connection.
func TestVersioningDraftSurvivesDatabaseReopen(t *testing.T) {
	r := setupRouter()
	author := createTestUser()
	suffix := common.RandInt()
	title := fmt.Sprintf("Restart Draft %d", suffix)
	slug, _ := verCreateArticle(t, r, author.ID, title)

	payload := fmt.Sprintf(
		`{"draft":{"title":%q,"description":"d","body":"draft survives restart","tagList":["persist%d"]},"baseVersion":1}`,
		title, suffix)
	w := verDo(t, r, http.MethodPut, "/api/articles/"+slug+"/draft", payload, author.ID)
	require.Equal(t, http.StatusOK, w.Code, "save draft before reopen: %s", w.Body.String())

	oldDB := test_db
	sqlDB, err := oldDB.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	test_db = common.TestDBInit()
	AutoMigrate()

	w = verDo(t, r, http.MethodGet, "/api/articles/"+slug+"/draft/preview", "", author.ID)
	require.Equal(t, http.StatusOK, w.Code, "draft after reopen: %s", w.Body.String())
	var resp struct {
		Draft ArticleDraftResponse `json:"draft"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "draft survives restart", resp.Draft.Body)
	assert.Equal(t, uint(1), resp.Draft.BaseVersion)
	assert.Contains(t, resp.Draft.TagList, fmt.Sprintf("persist%d", suffix))

	// The ledger and published article also survived.
	list := verFetchVersions(t, r, slug)
	assert.Equal(t, 1, list.Count)
}
