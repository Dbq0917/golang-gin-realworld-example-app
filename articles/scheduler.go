package articles

import (
	"context"
	"log"
	"time"

	"github.com/gothinkster/golang-gin-realworld-example-app/common"
	"gorm.io/gorm"
)

const (
	// defaultTickInterval is how often the scheduler scans for due rows.
	defaultTickInterval = 5 * time.Second
	// defaultLeaseTTL bounds how long a claim survives its owner. A crashed
	// instance can never block a row for longer than the TTL: once the lease
	// expires another instance (or a restarted one) may claim it.
	defaultLeaseTTL = 30 * time.Second
	// claimBatch caps the rows handled in one tick so a large backlog cannot
	// pin a single database transaction for too long.
	claimBatch = 100
)

// Scheduler publishes scheduled articles when their publish time arrives.
// Every state transition goes through a compare-and-swap in the database, so
// multiple instances sharing the database can never publish the same row:
// claiming is conditional on the row being unclaimed (or carrying an expired
// lease), and publishing is conditional on still owning the lease.
type Scheduler struct {
	instanceID   string
	tickInterval time.Duration
	leaseTTL     time.Duration
	now          func() time.Time
}

// NewScheduler builds a scheduler with production defaults. The instance ID
// identifies lease owners across processes.
func NewScheduler() *Scheduler {
	return newScheduler(common.RandString(16), defaultTickInterval, defaultLeaseTTL, func() time.Time {
		return time.Now().UTC()
	})
}

func newScheduler(instanceID string, tickInterval, leaseTTL time.Duration, now func() time.Time) *Scheduler {
	return &Scheduler{
		instanceID:   instanceID,
		tickInterval: tickInterval,
		leaseTTL:     leaseTTL,
		now:          now,
	}
}

// Run starts the background loop and blocks until ctx is cancelled. It runs
// one pass immediately so articles that came due while the process was down
// are recovered at startup instead of waiting for the first tick.
func (s *Scheduler) Run(ctx context.Context) {
	s.runOnce()
	ticker := time.NewTicker(s.tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runOnce()
		}
	}
}

// runOnce claims every due scheduled row this instance can win and publishes
// each under its own lease-guarded transaction.
func (s *Scheduler) runOnce() {
	claimed, err := s.claimDueArticles()
	if err != nil {
		log.Printf("article scheduler: claim due articles: %v", err)
		return
	}
	for i := range claimed {
		if err := s.publishClaimedArticle(claimed[i].ID); err != nil {
			log.Printf("article scheduler: publish article %d: %v", claimed[i].ID, err)
		}
	}
}

// claimDueArticles atomically takes ownership of due scheduled rows. The
// WHERE clause makes the UPDATE a compare-and-swap: a row is claimed only
// while it is still scheduled and either unclaimed or past its lease
// expiry. Two instances racing for the same row are serialized by the
// database, and only the winning UPDATE returns RowsAffected for that row.
func (s *Scheduler) claimDueArticles() ([]ArticleModel, error) {
	db := common.GetDB()
	now := s.now()
	leaseExpires := now.Add(s.leaseTTL)

	var candidates []ArticleModel
	err := db.Where("status = ? AND publish_at IS NOT NULL AND publish_at <= ?", StatusScheduled, now).
		Order("publish_at ASC").
		Limit(claimBatch).
		Find(&candidates).Error
	if err != nil {
		return nil, err
	}

	claimed := make([]ArticleModel, 0, len(candidates))
	for _, article := range candidates {
		result := db.Model(&ArticleModel{}).
			Where("id = ? AND status = ? AND (lease_owner IS NULL OR lease_expires_at IS NULL OR lease_expires_at <= ?)",
				article.ID, StatusScheduled, now).
			Updates(map[string]interface{}{
				"lease_owner":      s.instanceID,
				"lease_expires_at": leaseExpires,
			})
		if result.Error != nil {
			return claimed, result.Error
		}
		// SQLite may report RowsAffected == 0 when a row's values do not
		// change, so ownership is confirmed by reading the lease back rather
		// than trusting the change count. The conditional UPDATE already
		// guarantees only one writer can install this instance's lease.
		var leased ArticleModel
		if err := db.Select("lease_owner").Where("id = ?", article.ID).
			Take(&leased).Error; err != nil {
			return claimed, err
		}
		if leased.LeaseOwner != nil && *leased.LeaseOwner == s.instanceID {
			article.LeaseOwner = &s.instanceID
			article.LeaseExpiresAt = &leaseExpires
			claimed = append(claimed, article)
		}
	}
	return claimed, nil
}

// publishClaimedArticle flips a leased row to published. The lease-owner
// predicate means a stolen/expired lease can never cause a second publish:
// the instance that lost ownership flips nothing. The scheduled publish time
// is preserved rather than overwritten with the actual run time.
func (s *Scheduler) publishClaimedArticle(articleID uint) error {
	db := common.GetDB()
	return db.Transaction(func(tx *gorm.DB) error {
		// The lease-owner predicate is the guard: only this instance's lease
		// matches, so a lost/expired lease flips nothing and the row stays
		// scheduled for its current owner. The scheduled publish time is
		// preserved rather than overwritten with the actual run time.
		return tx.Model(&ArticleModel{}).
			Where("id = ? AND status = ? AND lease_owner = ?", articleID, StatusScheduled, s.instanceID).
			Updates(map[string]interface{}{
				"status":           StatusPublished,
				"lease_owner":      nil,
				"lease_expires_at": nil,
			}).Error
	})
}
