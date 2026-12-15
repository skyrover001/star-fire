package user_handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"star-fire/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestPriceCapPUTCompatibility(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	h := NewPriceCapHandler(models.NewUserPriceCapDB(db))
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("user_id", "user") })
	router.PUT("/price-caps/:model", h.UpsertPriceCap)
	router.GET("/price-caps", h.ListPriceCaps)
	router.DELETE("/price-caps/:model", h.DeletePriceCap)
	call := func(method, path, body string, status int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s %s: HTTP %d, %s", method, path, body, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	for _, bad := range []string{
		`{"max_ippm":0}`, `{"max_oppm":0}`, `{"max_ippm":null,"max_oppm":1}`,
		`{"max_ippm":-1,"max_oppm":1}`, `{"max_ippm":1,"max_oppm":1,"max_cippm":-1}`,
		`{"max_ippm":1,"max_oppm":1,"cache_cap_mode":"bounded"}`, `{"max_ippm":1,"max_oppm":1,"cache_cap_mode":"unknown"}`,
	} {
		call(http.MethodPut, "/price-caps/m", bad, 400)
	}
	for _, tc := range []struct {
		fields, mode string
		ceiling      float64
	}{
		{"", "", 0}, {`,"max_cippm":0`, "", 0},
		{`,"cache_cap_mode":"bounded","max_cippm":0`, "bounded", 0}, {"", "bounded", 0}, {`,"max_cippm":0`, "bounded", 0},
		{`,"max_cippm":2.5`, "bounded", 2.5}, {`,"max_cippm":0`, "bounded", 2.5},
		{`,"cache_cap_mode":"unlimited"`, "unlimited", 0}, {"", "unlimited", 0}, {`,"max_cippm":0`, "unlimited", 0},
	} {
		body := call(http.MethodPut, "/price-caps/m", `{"max_ippm":0,"max_oppm":0`+tc.fields+`}`, 200)
		var cap models.UserModelPriceCap
		if err := json.Unmarshal(body, &cap); err != nil {
			t.Fatal(err)
		}
		var mode string
		if cap.CacheCapMode != nil {
			mode = string(*cap.CacheCapMode)
		}
		if mode != tc.mode || cap.MaxCIPPM != tc.ceiling {
			t.Fatalf("PUT %s returned %s", tc.fields, body)
		}
	}
	var list struct {
		Caps []models.UserModelPriceCap `json:"price_caps"`
	}
	if err := json.Unmarshal(call(http.MethodGet, "/price-caps", "", 200), &list); err != nil || len(list.Caps) != 1 || list.Caps[0].CacheCapMode == nil || *list.Caps[0].CacheCapMode != models.CacheCapUnlimited {
		t.Fatalf("GET did not return the saved mode: %+v, %v", list, err)
	}
	call(http.MethodDelete, "/price-caps/m", "", 204)
	call(http.MethodDelete, "/price-caps/m", "", 404)
}
