package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"star-fire/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestPasswordRoutes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	server := &models.Server{UserDB: models.NewUserDB(db), APIKeyDB: models.NewAPIKeyDB(db)}
	for _, id := range []string{"alice", "bob"} {
		if err := server.UserDB.AddUser(&models.User{ID: id, Username: id, Email: id + "@example.org", Password: "before-change"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.APIKeyDB.SaveAPIKey(&models.APIKey{ID: "1", UserID: "alice", Key: "test-key", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	SetupRoutes(r, server)
	call := func(method, path, body, token string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: got HTTP %d, want %d", method, path, w.Code, status)
		}
		return w.Body.Bytes()
	}
	login := func(password string, status int) string {
		t.Helper()
		body := call(http.MethodPost, "/api/login", `{"username":"alice@example.org","password":"`+password+`"}`, "", status)
		var resp struct{ Token string }
		if err := json.Unmarshal(body, &resp); err != nil || (status == 200 && resp.Token == "") {
			t.Fatal("invalid login response")
		}
		return resp.Token
	}
	call(http.MethodPost, "/api/reset-password", `{"email":"alice@example.org","code":"123456","newPassword":"after-reset"}`, "", 400)
	const change = "/api/user/change-password"
	const body = `{"user_id":"bob","currentPassword":"before-change","newPassword":"after-change"}`
	call(http.MethodPost, change, body, "", 401)
	old := login("before-change", 200)
	call(http.MethodPost, change, `{"currentPassword":"incorrect","newPassword":"after-change"}`, old, 400)
	call(http.MethodPost, change, `{"currentPassword":"before-change","newPassword":"short"}`, old, 400)
	call(http.MethodPost, change, body, old, 200)
	call(http.MethodGet, "/api/user/balance", "", old, 401)
	// Authenticated GET /v1/messages returns 405 without contacting a model.
	call(http.MethodGet, "/v1/messages", "", old, 401)
	call(http.MethodGet, "/v1/messages", "", "test-key", 405)
	login("before-change", 401)
	fresh := login("after-change", 200)
	call(http.MethodGet, "/api/user/balance", "", fresh, 200)
	call(http.MethodGet, "/v1/messages", "", fresh, 405)
	if _, err := server.UserDB.ValidatePassword("bob", "before-change"); err != nil {
		t.Fatal("changed another account")
	}
}
