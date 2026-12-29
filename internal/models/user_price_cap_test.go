package models

import (
	"database/sql"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Set STARFIRE_CHAT_TEST_MYSQL_DSN to run the same contract tests on MySQL.
// Each test uses a fresh schema, regardless of the database named by the DSN.
func openChatTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := "chat_test_" + uuid.NewString()
	var dialector gorm.Dialector
	if dsn := os.Getenv("STARFIRE_CHAT_TEST_MYSQL_DSN"); dsn != "" {
		cfg, err := mysqldriver.ParseDSN(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DBName, cfg.ParseTime = "", true
		admin, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Close() })
		if _, err := admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.Exec("DROP DATABASE `" + name + "`"); err != nil {
				t.Error(err)
			}
		})
		cfg.DBName = name
		dialector = mysqlDialect(cfg.FormatDSN())
	} else {
		path := name + ".sqlite"
		dialector = sqlite.Open(path + "?_pragma=busy_timeout(10000)")
		t.Cleanup(func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		})
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(8)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	if dialector.Name() == "sqlite" {
		if err := db.Exec("PRAGMA journal_mode=WAL").Error; err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestChatGatewayIdentityIndexes(t *testing.T) {
	db := openChatTestDB(t)
	for _, tc := range []struct {
		table any
		key   []string
	}{
		{&User{}, []string{"username"}}, {&APIKey{}, []string{"key_value"}},
		{&RechargeRecord{}, []string{"order_id"}}, {&UserModelPriceCap{}, []string{"user_id", "model"}},
	} {
		// Check both first boot and a subsequent boot against the same schema.
		for range 2 {
			if err := db.AutoMigrate(tc.table); err != nil {
				t.Fatalf("migrate %T: %v", tc.table, err)
			}
		}
		indexes, err := db.Migrator().GetIndexes(tc.table)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(indexes, func(idx gorm.Index) bool {
			unique, _ := idx.Unique()
			return unique && slices.Equal(idx.Columns(), tc.key)
		}) {
			t.Errorf("%T missing unique key on %v", tc.table, tc.key)
		}
	}
}

func TestChatPriceAllows(t *testing.T) {
	cap := ChatPrice{2, 3, .5}
	if !cap.Allows(cap) || !cap.Allows(ChatPrice{}) || !(ChatPrice{}).Allows(ChatPrice{}) {
		t.Fatal("inclusive and free ceilings must allow matching quotes")
	}
	for dim := range 3 {
		q := cap
		price := []*float64{&q.IPPM, &q.OPPM, &q.CIPPM}[dim]
		for _, value := range []float64{*price + .01, -.01, math.NaN(), math.Inf(1), math.Inf(-1)} {
			*price = value
			if cap.Allows(q) {
				t.Errorf("accepted invalid or over-cap quote %+v", q)
			}
		}
	}
}

func TestChatPriceCapSchemaUpgrade(t *testing.T) {
	db := openChatTestDB(t)
	// The original schema used GORM's price column names and had no mode.
	type legacyCap struct {
		ID                   string  `gorm:"primaryKey"`
		UserID, Model        string  `gorm:"size:320;uniqueIndex:idx_user_model;not null"`
		MaxIPPM, MaxOPPM     float64 `gorm:"not null"`
		MaxCIPPM             float64 `gorm:"not null;default:0"`
		CreatedAt, UpdatedAt time.Time
	}
	table := db.Table("user_model_price_caps")
	if err := table.AutoMigrate(&legacyCap{}); err != nil {
		t.Fatal(err)
	}
	// Some MySQL installations already have wider indexed identifiers. An
	// additive cache-mode upgrade must preserve both the values and the width.
	longModel := strings.Repeat("m", 250)
	rows := []legacyCap{
		{ID: "zero", UserID: "u", Model: "zero", MaxIPPM: 2, MaxOPPM: 3},
		{ID: "paid", UserID: "u", Model: longModel, MaxIPPM: 2, MaxOPPM: 3, MaxCIPPM: .5},
	}
	if err := table.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	p := NewUserPriceCapDB(db)
	for _, row := range rows {
		got, amb, err := p.ChatPriceCap(row.UserID, row.Model)
		if got != (ChatPrice{2, 3, row.MaxCIPPM}) || amb != (row.MaxCIPPM == 0) || err != nil {
			t.Fatalf("upgrade of %s: %+v, ambiguous=%t, err=%v", row.Model, got, amb, err)
		}
	}
	if _, err := p.Upsert("u", strings.Repeat("x", 320), 1, 2, .5); err != nil {
		t.Fatalf("existing model key width lost: %v", err)
	}
}

func TestChatPriceCapModes(t *testing.T) {
	db := openChatTestDB(t)
	p := NewUserPriceCapDB(db)
	check := func(want ChatPrice, ambiguous bool) {
		t.Helper()
		got, amb, err := p.ChatPriceCap("user", "model")
		if got != want || amb != ambiguous || err != nil {
			t.Fatalf("ChatPriceCap = %+v, %t, %v; want %+v, %t", got, amb, err, want, ambiguous)
		}
	}
	unlimited := ChatPrice{math.MaxFloat64, math.MaxFloat64, math.MaxFloat64}
	check(unlimited, false)
	p.GetPriceCap("user", "model") // prime the legacy read cache
	old := UserModelPriceCap{ID: "old", UserID: "user", Model: "model", MaxIPPM: 2, MaxOPPM: 3, MaxCIPPM: .5}
	if err := db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, .5}, false)
	if _, err := p.Upsert("user", "model", 2, 3, 0); err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, .5}, false)
	if err := db.Model(&old).Update("MaxCIPPM", 0).Error; err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, 0}, true)
	if _, err := p.Upsert("user", "model", 2, 3, 0); err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, 0}, true)
	zero, bounded, noLimit := 0., CacheCapBounded, CacheCapUnlimited
	if _, err := p.UpsertWithCacheMode("user", "model", 0, 0, &zero, &bounded); err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{}, false)
	if _, err := p.UpsertWithCacheMode("user", "model", 2, 3, nil, nil); err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, 0}, false)
	if _, err := p.UpsertWithCacheMode("user", "model", 2, 3, nil, &noLimit); err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, math.MaxFloat64}, false)
	if _, err := p.Upsert("user", "model", 2, 3, .75); err != nil {
		t.Fatal(err)
	}
	check(ChatPrice{2, 3, .75}, false)
	if _, err := p.Upsert("user", "model", math.Inf(1), 3, .75); !errors.Is(err, ErrInvalidPriceCap) {
		t.Fatalf("invalid ceiling: %v", err)
	}
	if err := db.Model(&old).Update("cache_cap_mode", "unknown").Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ChatPriceCap("user", "model"); !errors.Is(err, ErrInvalidPriceCap) {
		t.Fatalf("invalid stored mode: %v", err)
	}
	if err := p.Delete("user", "model"); err != nil {
		t.Fatal(err)
	}
	check(unlimited, false)
	if err := db.Migrator().DropTable(&UserModelPriceCap{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ChatPriceCap("user", "model"); err == nil {
		t.Fatal("database error became an unlimited cap")
	}
}

func TestChatPriceCapConcurrentCompatibility(t *testing.T) {
	db := openChatTestDB(t)
	current, legacy := NewUserPriceCapDB(db), &UserPriceCapDB{db: db}
	for _, tc := range []struct {
		user, oldID string
		ceiling     float64
	}{{"new", "", 0}, {"old", "original-cap-id", .42}} {
		if tc.oldID != "" {
			if err := db.Create(&UserModelPriceCap{ID: tc.oldID, UserID: tc.user, Model: "m"}).Error; err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				var err error
				switch i {
				case 0:
					mode := CacheCapBounded
					_, err = current.UpsertWithCacheMode(tc.user, "m", 2, 3, &tc.ceiling, &mode)
				default:
					if i%2 == 0 {
						_, err = legacy.Upsert(tc.user, "m", 2, 3, 0)
					} else {
						_, err = legacy.UpsertWithCacheMode(tc.user, "m", 2, 3, nil, nil)
					}
				}
				if err != nil {
					t.Errorf("PUT for %s: %v", tc.user, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		rows, err := legacy.GetByUser(tc.user)
		if err != nil || len(rows) != 1 || rows[0].CacheCapMode == nil || *rows[0].CacheCapMode != CacheCapBounded || rows[0].MaxCIPPM != tc.ceiling || (tc.oldID != "" && rows[0].ID != tc.oldID) {
			t.Fatalf("racing legacy PUT replaced cap for %s: %+v, %v", tc.user, rows, err)
		}
	}
}
