package articles

import (
	"log"
	"time"

	"github.com/gothinkster/golang-gin-realworld-example-app/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AutoMigrate keeps the article-side schema current and repairs rows left
// behind by older versions. Rows created before scheduling existed have no
// publish time: backfilling them to published (dated by their created_at)
// keeps the whole legacy corpus visible under the new read filter.
func AutoMigrate() {
	db := common.GetDB()

	if err := db.AutoMigrate(&ArticleModel{}); err != nil {
		log.Printf("articles migrate: article model: %v", err)
	}
	if err := db.AutoMigrate(&TagModel{}); err != nil {
		log.Printf("articles migrate: tag model: %v", err)
	}
	if err := db.AutoMigrate(&FavoriteModel{}); err != nil {
		log.Printf("articles migrate: favorite model: %v", err)
	}
	if err := db.AutoMigrate(&ArticleUserModel{}); err != nil {
		log.Printf("articles migrate: article user model: %v", err)
	}
	if err := db.AutoMigrate(&CommentModel{}); err != nil {
		log.Printf("articles migrate: comment model: %v", err)
	}

	backfillLegacyArticles(db)
}

// backfillLegacyArticles upgrades pre-scheduling rows: any article without a
// publish time is treated as an already-published legacy article. The
// publish time defaults to created_at so list ordering and visibility stay
// consistent with how the article behaved before the upgrade.
func backfillLegacyArticles(db *gorm.DB) {
	now := time.Now().UTC()
	err := db.Model(&ArticleModel{}).
		Where(clause.Eq{Column: clause.Column{Name: "publish_at"}, Value: nil}).
		Updates(map[string]interface{}{
			"status":     StatusPublished,
			"publish_at": gorm.Expr("COALESCE(created_at, ?)", now),
		}).Error
	if err != nil {
		log.Printf("articles migrate: backfill legacy articles: %v", err)
	}
}
