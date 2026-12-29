package user_handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"star-fire/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestPasswordReset(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	s := &models.Server{UserDB: models.NewUserDB(db), SystemConfigDB: models.NewSystemConfigDB(db)}
	if err := s.UserDB.InitDefaultUsers(); err != nil {
		t.Fatal(err)
	}
	h := NewUserHandler(s)
	r := gin.New()
	r.POST("/send-code", h.SendVerificationCode)
	r.POST("/register", func(c *gin.Context) { h.Register(c, s) })
	r.POST("/reset-password", h.ResetPassword)
	post := func(path, body string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s got status %d, want %d", path, w.Code, want)
		}
		return w.Body.String()
	}
	var code, recipient string
	var mailErr error
	sent := 0
	h.sendMail = func(to, subject, body string) error {
		sent++
		recipient = to
		code = regexp.MustCompile(`[0-9]{6}`).FindString(body)
		if code == "" || (strings.Contains(subject, "重置密码") && !strings.Contains(body, "重置密码")) {
			t.Fatal("missing code or wrong email purpose")
		}
		return mailErr
	}
	const send = `{"email":"alice@example.org","purpose":"reset-password"}`
	reset := func(code, password string, status int) {
		t.Helper()
		post("/reset-password", `{"email":"ALICE@example.org","code":"`+code+`","newPassword":"`+password+`"}`, status)
	}
	unknown := post("/send-code", send, 200)
	if sent != 0 {
		t.Fatal("sent reset code for unknown email")
	}
	post("/send-code", `{"email":"Alice@example.org"}`, 200)
	reset(code, "after-reset", 400)
	post("/register", `{"email":"Alice@example.org","code":"`+code+`","username":"alice","password":"before-reset"}`, 200)
	mailErr = errors.New("private SMTP details")
	if body := post("/send-code", send, 500); strings.Contains(body, mailErr.Error()) {
		t.Fatal("SMTP details returned to client")
	}
	reset(code, "after-reset", 400)
	mailErr = nil
	if body := post("/send-code", send, 200); body != unknown || recipient != "Alice@example.org" || strings.Contains(body, code) {
		t.Fatal("reset should send only to the registered address and give a generic response")
	}
	post("/send-code", send, 200)
	if sent != 3 {
		t.Fatal("repeated request sent another reset code during cooldown")
	}
	reset(code, "short", 400)
	reset(code, strings.Repeat("星", 25), 400)
	reset(code, "after-reset", 200)
	reset(code, "second-reset", 400)
	if _, err := s.UserDB.ValidatePassword("alice", "before-reset"); err == nil {
		t.Fatal("old password still accepted")
	}
	user, err := s.UserDB.ValidatePassword("alice", "after-reset")
	if err != nil || user.SessionVersion != 1 {
		t.Fatal("reset did not change the password and revoke old sessions")
	}
	post("/send-code", send, 200)
	if ok, err := s.UserDB.ReplacePassword(user.ID, user.Email, user.SessionVersion, "changed-later"); err != nil || !ok {
		t.Fatal("password update failed")
	}
	reset(code, "stale-reset", 400)
	if _, err := s.UserDB.ValidatePassword("alice", "changed-later"); err != nil {
		t.Fatal("stale reset overwrote newer password")
	}
	if err := s.UserDB.AddUser(&models.User{ID: "4", Username: "other", Email: "alice@example.org", Password: "unrelated"}); err != nil {
		t.Fatal(err)
	}
	before := sent
	if body := post("/send-code", send, 200); sent != before || body != unknown {
		t.Fatal("ambiguous address should not select a reset target")
	}
}

func TestPasswordCodeLimits(t *testing.T) {
	h := NewUserHandler(&models.Server{})
	key := codeKey{"a@example.org", resetCode}
	h.codes[key] = &codeInfo{code: "012345", expiresAt: time.Now().Add(-time.Second)}
	if h.consumeCode(key, "012345") != nil {
		t.Fatal("expired code accepted")
	}
	h.codes[key] = &codeInfo{code: "012345", expiresAt: time.Now().Add(time.Minute)}
	for i := 0; i < 5; i++ {
		if h.consumeCode(key, "999999") != nil {
			t.Fatal("wrong code accepted")
		}
	}
	if h.consumeCode(key, "012345") != nil {
		t.Fatal("exhausted code accepted")
	}
	h.codes[key] = &codeInfo{code: "012345", expiresAt: time.Now().Add(time.Minute)}
	if h.consumeCode(codeKey{key.email, registerCode}, "012345") != nil {
		t.Fatal("reset code accepted for registration")
	}
	results := make(chan *codeInfo, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- h.consumeCode(key, "012345") }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatal("exactly one concurrent submission should succeed")
	}
}
