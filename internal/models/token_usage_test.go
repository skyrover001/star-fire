package models

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestPublicHomepageStatsEmptyListsAreJSONArrays(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	usageDB := NewTokenUsageDB(db)
	stats, err := usageDB.GetPublicHomepageStats(NewClientDB(db), NewUserDB(db))
	if err != nil {
		t.Fatal(err)
	}

	if stats.ModelStats == nil || stats.DailyTrend == nil || stats.ModelRank == nil || stats.ContributorRank == nil {
		t.Fatalf("homepage lists must be non-nil: %+v", stats)
	}

	body, err := json.Marshal(stats)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"model_stats", "daily_trend", "model_rank", "contributor_rank"} {
		if string(fields[field]) != "[]" {
			t.Fatalf("%s = %s, want []", field, fields[field])
		}
	}
}

func TestUsageSupplySeparation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	usageDB := NewTokenUsageDB(db)
	now := time.Now()
	for _, clientID := range []string{"personal-client", "direct:backend", ""} {
		if err := usageDB.SaveTokenUsage(&TokenUsage{RequestID: clientID, UserID: "consumer", ClientID: clientID, Model: "model", InputTokens: 10, OutputTokens: 2, TotalTokens: 12, IPPM: 2, OPPM: 6, Cost: 0.000032, Timestamp: now}); err != nil {
			t.Fatal(err)
		}
	}
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	market, err := usageDB.GetModelMarketStats(start, end)
	if err != nil || len(market) != 1 {
		t.Fatalf("market stats: %+v, %v", market, err)
	}
	if market[0].ClientCount != 1 {
		t.Fatalf("personal client count = %d, want 1", market[0].ClientCount)
	}
	if market[0].DirectCount != 1 {
		t.Fatalf("direct count = %d, want 1", market[0].DirectCount)
	}
	// 供给来源拆分：direct 1 次 / personal 1 次，空 client_id 不计入任何一方
	if market[0].DirectCalls != 1 || market[0].DirectTokens != 12 {
		t.Fatalf("direct split = %d calls / %d tokens, want 1 / 12", market[0].DirectCalls, market[0].DirectTokens)
	}
	if market[0].PersonalCalls != 1 || market[0].PersonalTokens != 12 {
		t.Fatalf("personal split = %d calls / %d tokens, want 1 / 12", market[0].PersonalCalls, market[0].PersonalTokens)
	}
	if market[0].DirectCalls+market[0].PersonalCalls != 2 {
		t.Fatalf("split calls must exclude empty client_id: direct=%d personal=%d", market[0].DirectCalls, market[0].PersonalCalls)
	}
	for _, getStats := range []func() (map[string]float64, error){
		func() (map[string]float64, error) { return usageDB.GetUsageTotalStatsByUserID("consumer") },
		func() (map[string]float64, error) { return usageDB.GetUsageStatsByUserID("consumer", start, end) },
	} {
		stats, err := getStats()
		if err != nil || stats["client_count"] != 1 || stats["direct_count"] != 1 || stats["total_calls"] != 3 {
			t.Fatalf("incorrect supply counts: %+v, %v", stats, err)
		}
	}
	direct, err := usageDB.GetDirectBackendUsage("model", start, end)
	if err != nil || len(direct) != 1 || direct["backend"].Calls != 1 || direct["backend"].TotalTokens != 12 {
		t.Fatalf("incorrect direct usage: %+v, %v", direct, err)
	}
	income, err := usageDB.GetIncomeStatsByTimeRange([]string{"personal-client", "direct:backend", ""}, start, end)
	if err != nil || income["total_calls"] != 1 {
		t.Fatalf("personal income must exclude direct and unknown sources: %+v, %v", income, err)
	}
	clientDB := NewClientDB(db)
	for _, clientID := range []string{"personal-client", "direct:backend"} {
		if err := clientDB.SaveClient(&Client{ID: clientID, UserID: "owner"}); err != nil {
			t.Fatal(err)
		}
	}
	totals, err := usageDB.GetTotalIncomeStatsByUserID("owner", clientDB)
	if err != nil || totals["total_calls"] != 1 || totals["client_count"] != 1 || totals["unique_users"] != 1 || totals["max_income"] != 0.000032 || totals["min_income"] != 0.000032 {
		t.Fatalf("incorrect personal lifetime income stats: %+v, %v", totals, err)
	}
	models, err := usageDB.GetUsageStatsByModel("consumer", start, end)
	if err != nil || len(models) != 1 || models[0].ClientCount != 1 || models[0].DirectCount != 1 || models[0].UncachedInputCost <= 0 || models[0].OutputCost <= 0 {
		t.Fatalf("incorrect usage model breakdown: %+v, %v", models, err)
	}
	usage, total, err := usageDB.GetUserTokenUsagePaged("consumer", start, end, 1, 10)
	if err != nil || len(usage) != 3 || total != 3 {
		t.Fatalf("consumer usage must retain all sources: %+v, total=%d, err=%v", usage, total, err)
	}
}
