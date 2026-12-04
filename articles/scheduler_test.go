package articles

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gothinkster/golang-gin-realworld-example-app/common"
	"github.com/gothinkster/golang-gin-realworld-example-app/users"
	"github.com/stretchr/testify/assert"
)

func createScheduledArticle(t *testing.T, publishAt time.Time) (ArticleModel, users.UserModel) {
	t.Helper()
	user := createTestUser()
	articleUserModel := GetArticleUserModel(user)
	article := ArticleModel{
		Slug:        fmt.Sprintf("scheduled-%d", common.RandInt()),
		Title:       fmt.Sprintf("Scheduled Article %d", common.RandInt()),
		Description: "Test Description",
		Body:        "Test Body",
		Status:      StatusForPublishAt(publishAt, time.Now().UTC()),
		PublishAt:   &publishAt,
		Author:      articleUserModel,
		AuthorID:    articleUserModel.ID,
	}
	assert.NoError(t, SaveOne(&article))
	return article, user
}

func reloadArticle(t *testing.T, id uint) ArticleModel {
	t.Helper()
	var article ArticleModel
	assert.NoError(t, common.GetDB().First(&article, id).Error)
	return article
}

// A scheduled article must be invisible to every public read path until its
// publish time arrives, then show up once the scheduler publishes it.
func TestScheduledArticleVisibility(t *testing.T) {
	asserts := assert.New(t)

	future := time.Now().UTC().Add(2 * time.Hour)
	article, _ := createScheduledArticle(t, future)

	// Not directly retrievable.
	_, err := FindOnePublishedArticle(&ArticleModel{Slug: article.Slug})
	asserts.Error(err, "scheduled article should not be publicly retrievable")

	// Absent from the public list.
	models, count, err := FindManyArticle("", "", "50", "0", "")
	asserts.NoError(err)
	for _, model := range models {
		asserts.NotEqual(article.ID, model.ID, "scheduled article must not appear in the list")
	}

	// The scheduler must not touch rows whose time has not arrived.
	scheduler := newScheduler("visibility-instance", time.Second, time.Second, func() time.Time {
		return time.Now().UTC()
	})
	scheduler.runOnce()
	article = reloadArticle(t, article.ID)
	asserts.Equal(StatusScheduled, article.Status, "future article stays scheduled")

	// After the publish time passes, one run publishes and reveals the row.
	past := time.Now().UTC().Add(-time.Minute)
	assert.NoError(t, common.GetDB().Model(&ArticleModel{}).Where("id = ?", article.ID).
		Update("publish_at", past).Error)
	scheduler.runOnce()

	article = reloadArticle(t, article.ID)
	asserts.Equal(StatusPublished, article.Status, "due article gets published")
	asserts.Nil(article.LeaseOwner, "lease is released after publishing")

	published, err := FindOnePublishedArticle(&ArticleModel{Slug: article.Slug})
	asserts.NoError(err, "published article is publicly retrievable")
	asserts.Equal(article.ID, published.ID)

	_, count, err = FindManyArticle("", "", "50", "0", "")
	asserts.NoError(err)
	asserts.GreaterOrEqual(count, 1, "published article appears in the list")
}

// Two scheduler instances racing for the same due row: exactly one wins the
// claim and the row is published exactly once, preserving the scheduled time.
func TestSchedulerLeaseMutualExclusion(t *testing.T) {
	asserts := assert.New(t)

	// Build a scheduled row whose time has already come due: create it in the
	// future so it stays scheduled, then move publish_at into the past to
	// simulate the scheduler missing its moment.
	article, _ := createScheduledArticle(t, time.Now().UTC().Add(time.Hour))
	publishAt := time.Now().UTC().Add(-time.Minute)
	assert.NoError(t, common.GetDB().Model(&ArticleModel{}).Where("id = ?", article.ID).
		Update("publish_at", publishAt).Error)

	first := newScheduler("instance-a", time.Second, time.Minute, func() time.Time { return time.Now().UTC() })
	second := newScheduler("instance-b", time.Second, time.Minute, func() time.Time { return time.Now().UTC() })

	claimedByA, err := first.claimDueArticles()
	asserts.NoError(err)
	asserts.Len(claimedByA, 1, "first instance claims the due row")

	claimedByB, err := second.claimDueArticles()
	asserts.NoError(err)
	asserts.Empty(claimedByB, "second instance cannot claim a row held by a live lease")

	assert.NoError(t, first.publishClaimedArticle(article.ID))

	// The non-owner's publish is a no-op, so no double publish can occur.
	assert.NoError(t, second.publishClaimedArticle(article.ID))

	article = reloadArticle(t, article.ID)
	asserts.Equal(StatusPublished, article.Status)
	asserts.WithinDuration(publishAt, *article.PublishAt, time.Second, "scheduled time is preserved, not overwritten")
	asserts.Nil(article.LeaseOwner)
}

// A lease left behind by a crashed process is reclaimed once it expires, so a
// restart around the due moment never strands the row.
func TestSchedulerReclaimsExpiredLeaseAtStartup(t *testing.T) {
	asserts := assert.New(t)

	article, _ := createScheduledArticle(t, time.Now().UTC().Add(time.Hour))
	publishAt := time.Now().UTC().Add(-time.Minute)
	assert.NoError(t, common.GetDB().Model(&ArticleModel{}).Where("id = ?", article.ID).
		Update("publish_at", publishAt).Error)
	deadOwner := "crashed-instance"
	expiredAt := time.Now().UTC().Add(-time.Second)
	assert.NoError(t, common.GetDB().Model(&ArticleModel{}).Where("id = ?", article.ID).
		Updates(map[string]interface{}{
			"lease_owner":      deadOwner,
			"lease_expires_at": expiredAt,
		}).Error)

	scheduler := newScheduler("restarted-instance", time.Second, time.Minute, func() time.Time { return time.Now().UTC() })
	scheduler.runOnce()

	article = reloadArticle(t, article.ID)
	asserts.Equal(StatusPublished, article.Status, "expired lease is reclaimed and the row is published")
	asserts.Nil(article.LeaseOwner)
}

// Rows predating the scheduling feature have no publish time. The migration
// backfills them to published so they do not vanish from public reads.
func TestMigrationBackfillsLegacyArticles(t *testing.T) {
	asserts := assert.New(t)

	user := createTestUser()
	articleUserModel := GetArticleUserModel(user)
	legacy := ArticleModel{
		Slug:        fmt.Sprintf("legacy-%d", common.RandInt()),
		Title:       fmt.Sprintf("Legacy Article %d", common.RandInt()),
		Description: "Test Description",
		Body:        "Test Body",
		Author:      articleUserModel,
		AuthorID:    articleUserModel.ID,
	}
	assert.NoError(t, common.GetDB().Unscoped().Exec(
		"INSERT INTO article_models (created_at, updated_at, slug, title, description, body, author_id) VALUES (?, ?, ?, ?, ?, ?, ?)",
		time.Now().UTC().Add(-48*time.Hour), time.Now().UTC().Add(-48*time.Hour),
		legacy.Slug, legacy.Title, legacy.Description, legacy.Body, articleUserModel.ID,
	).Error)

	AutoMigrate()

	var backfilled ArticleModel
	assert.NoError(t, common.GetDB().Where("slug = ?", legacy.Slug).First(&backfilled).Error)
	asserts.Equal(StatusPublished, backfilled.Status, "legacy article is marked published")
	asserts.NotNil(backfilled.PublishAt, "legacy article gets a publish time")

	_, err := FindOnePublishedArticle(&ArticleModel{Slug: legacy.Slug})
	asserts.NoError(err, "backfilled legacy article stays publicly readable")
}

// Creating through the API with a future publishAt yields a hidden scheduled
// article; an explicit null publishAt is rejected.
func TestArticleCreateSchedulingViaAPI(t *testing.T) {
	asserts := assert.New(t)
	r := setupRouter()
	user := createTestUser()

	future := time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"article":{"title":"API Scheduled %d","description":"d","body":"b","publishAt":%q}}`,
		common.RandInt(), future)
	req, _ := http.NewRequest(http.MethodPost, "/api/articles", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	common.HeaderTokenMock(req, user.ID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	asserts.Equal(http.StatusCreated, w.Code)

	var resp struct {
		Article struct {
			Slug   string `json:"slug"`
			Status string `json:"status"`
		} `json:"article"`
	}
	asserts.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	asserts.Equal(StatusScheduled, resp.Article.Status)

	_, err := FindOnePublishedArticle(&ArticleModel{Slug: resp.Article.Slug})
	asserts.Error(err, "scheduled article is hidden from public reads")

	// Explicit null is a validation error rather than silently ignored.
	req, _ = http.NewRequest(http.MethodPost, "/api/articles", bytes.NewBufferString(
		`{"article":{"title":"Null Publish Article","description":"d","body":"b","publishAt":null}}`))
	req.Header.Set("Content-Type", "application/json")
	common.HeaderTokenMock(req, user.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	asserts.Equal(http.StatusUnprocessableEntity, w.Code)
	asserts.Contains(w.Body.String(), `"publishAt"`)
}

// A title/body edit carrying a new publish time lands in one write: the
// schedule is retained (re-armed) instead of being dropped by the retitle.
func TestArticleUpdateKeepsScheduleInSameWrite(t *testing.T) {
	asserts := assert.New(t)
	r := setupRouter()

	originalAt := time.Now().UTC().Add(2 * time.Hour)
	article, user := createScheduledArticle(t, originalAt)

	newAt := time.Now().UTC().Add(5 * time.Hour).Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"article":{"title":"Retitled Scheduled %d","body":"new body","publishAt":%q}}`,
		common.RandInt(), newAt)
	req, _ := http.NewRequest(http.MethodPut, "/api/articles/"+article.Slug, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	common.HeaderTokenMock(req, user.ID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	asserts.Equal(http.StatusOK, w.Code, "combined update should succeed")

	updated := reloadArticle(t, article.ID)
	asserts.Equal(StatusScheduled, updated.Status, "article stays scheduled after retitle")
	asserts.NotNil(updated.PublishAt)
	expectedAt := time.Now().UTC().Add(5 * time.Hour)
	asserts.WithinDuration(expectedAt, *updated.PublishAt, time.Second,
		"new publish time is stored in the same write")
	asserts.Nil(updated.LeaseOwner, "reschedule releases any lease")

	// A plain retitle without publishAt leaves the schedule untouched.
	req, _ = http.NewRequest(http.MethodPut, "/api/articles/"+updated.Slug, bytes.NewBufferString(
		`{"article":{"title":"Plain Retitle Only"}}`))
	req.Header.Set("Content-Type", "application/json")
	common.HeaderTokenMock(req, user.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	asserts.Equal(http.StatusOK, w.Code)
	again := reloadArticle(t, article.ID)
	asserts.Equal(StatusScheduled, again.Status, "title-only edit preserves the schedule")
	asserts.WithinDuration(*updated.PublishAt, *again.PublishAt, time.Second)

	// Moving the time to the past publishes it immediately in the same write.
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	req, _ = http.NewRequest(http.MethodPut, "/api/articles/"+again.Slug, bytes.NewBufferString(
		fmt.Sprintf(`{"article":{"publishAt":%q}}`, past)))
	req.Header.Set("Content-Type", "application/json")
	common.HeaderTokenMock(req, user.ID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	asserts.Equal(http.StatusOK, w.Code)
	published, err := FindOnePublishedArticle(&ArticleModel{Slug: again.Slug})
	asserts.NoError(err, "past publish time makes the article publicly readable at once")
	asserts.Equal(StatusPublished, published.Status)
}

// Articles created without an explicit publish time default to published and
// remain visible, preserving the original RealWorld behavior.
func TestDefaultArticleIsPublishedAndVisible(t *testing.T) {
	asserts := assert.New(t)

	user := createTestUser()
	articleUserModel := GetArticleUserModel(user)
	article := ArticleModel{
		Slug:        fmt.Sprintf("default-article-%d", common.RandInt()),
		Title:       fmt.Sprintf("Default Article %d", common.RandInt()),
		Description: "Test Description",
		Body:        "Test Body",
		Author:      articleUserModel,
		AuthorID:    articleUserModel.ID,
	}
	assert.NoError(t, SaveOne(&article))
	asserts.Equal(StatusPublished, article.Status)
	asserts.NotNil(article.PublishAt)

	_, err := FindOnePublishedArticle(&ArticleModel{Slug: article.Slug})
	assert.NoError(t, err, "default article is publicly readable")
}

// Scheduled articles never leak into an authenticated user's feed.
func TestScheduledArticleHiddenFromFeed(t *testing.T) {
	asserts := assert.New(t)

	author := createTestUser()
	follower := createTestUser()

	followerArticleUser := GetArticleUserModel(follower)

	follow := users.FollowModel{
		FollowingID:  author.ID,
		FollowedByID: follower.ID,
	}
	assert.NoError(t, common.GetDB().Create(&follow).Error)

	future := time.Now().UTC().Add(time.Hour)
	scheduled, _ := createScheduledArticle(t, future)

	models, _, err := followerArticleUser.GetArticleFeed("50", "0")
	asserts.NoError(err)
	for _, model := range models {
		asserts.NotEqual(scheduled.ID, model.ID, "scheduled article must not appear in the feed")
	}
}
