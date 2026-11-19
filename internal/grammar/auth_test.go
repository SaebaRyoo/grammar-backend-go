package grammar

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const nodePasswordFixture = "0123456789abcdef0123456789abcdef:80fcc0af3c986ecaf6b5a5f59540bbf99e0d68b648370b1963e4498890c10769f8ccbb49a1423a1bdda73a89dabbe21c17df8a7b3f39c1855cb231f9c375f8eb"

func TestNodeScryptPasswordCompatibility(t *testing.T) {
	if !passwordMatches("Integration-only-9347!", nodePasswordFixture) {
		t.Fatal("Node crypto.scrypt fixture did not verify")
	}
	for _, encoded := range []string{nodePasswordFixture, "broken", "salt:bad", "0123456789abcdef:" + strings.Repeat("0", 128)} {
		if passwordMatches("incorrect-password", encoded) {
			t.Fatal("invalid password/hash accepted")
		}
	}
	encoded, err := passwordHash("A new password-123!")
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Split(encoded, ":")[0]) != 32 || !passwordMatches("A new password-123!", encoded) {
		t.Fatal("new password format is incompatible")
	}
}

func TestOpaqueGuestAndBearerFormats(t *testing.T) {
	auth := &Auth{SecureCookies: true}
	first := httptest.NewRecorder()
	identity, err := auth.Identity(first, httptest.NewRequest(http.MethodGet, "/api/auth", nil))
	if err != nil {
		t.Fatal(err)
	}
	guest := first.Header().Get("X-Guest-Token")
	if !validOpaqueToken(guest) || identity.Owner != "guest:"+tokenHash(guest) || identity.User != nil {
		t.Fatal("guest format incorrect")
	}
	cookies := first.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].Path != "/" || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatal("guest cookie attributes incorrect")
	}
	request := httptest.NewRequest(http.MethodGet, "/api/auth", nil)
	request.Header.Set("X-Guest-Token", guest)
	repeated, err := auth.Identity(httptest.NewRecorder(), request)
	if err != nil || repeated.Owner != identity.Owner {
		t.Fatal("mobile guest header does not preserve owner")
	}
	request.Header.Set("Authorization", "Bearer malformed")
	if _, err := auth.Identity(httptest.NewRecorder(), request); err == nil {
		t.Fatal("malformed Bearer silently became a guest")
	}
	request.Header.Del("Authorization")
	request.Header.Set("X-Guest-Token", "malformed")
	if _, err := auth.Identity(httptest.NewRecorder(), request); err == nil {
		t.Fatal("malformed guest header accepted")
	}
}

func TestAuthThrottleIsBoundedAndExpires(t *testing.T) {
	auth := &Auth{}
	now := time.Now()
	for i := 0; i < 10; i++ {
		if !auth.allowAttempt("a@example.test", now) {
			t.Fatal("rejected before limit")
		}
	}
	if auth.allowAttempt("a@example.test", now) {
		t.Fatal("throttle limit not enforced")
	}
	if !auth.allowAttempt("a@example.test", now.Add(16*time.Minute)) {
		t.Fatal("expired throttle did not reset")
	}
	auth.clearAttempts("a@example.test")
	if !auth.allowAttempt("a@example.test", now) {
		t.Fatal("successful login cannot reset counter")
	}
	if !validEmail("person@example.test") || validEmail("User <person@example.test>") || validEmail("not-an-email") {
		t.Fatal("email validation incorrect")
	}
	if jsStringLength("😀") != 2 {
		t.Fatal("password length no longer matches Node UTF-16 counting")
	}
}

func authCall(auth *Auth, method string, body any, token, guest string) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	request := httptest.NewRequest(method, "/api/auth", bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if guest != "" {
		request.Header.Set("X-Guest-Token", guest)
	}
	result := httptest.NewRecorder()
	auth.ServeHTTP(result, request)
	return result
}

func TestPostgresAuthPreservesNodeAccountsAndNativeTokens(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, ORM: orm, RetentionDays: 7}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	auth := &Auth{Store: store, SecureCookies: true}
	legacyID, newEmail, sessionID := NewID(), "go-auth-"+NewID()+"@example.test", NewID()
	legacyEmail := "go-legacy-" + legacyID + "@example.test"
	guest, _ := newOpaqueToken()
	legacyToken, _ := newOpaqueToken()
	if _, err = db.ExecContext(ctx, "INSERT INTO app_users(id,email,name,password_hash) VALUES($1,$2,$3,$4)", legacyID, legacyEmail, "Existing account", nodePasswordFixture); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(ctx, "DELETE FROM app_users WHERE email IN ($1,$2)", legacyEmail, newEmail)
	if _, err = db.ExecContext(ctx, "INSERT INTO auth_sessions(token_hash,user_id,expires_at) VALUES($1,$2,now()+interval '1 day')", tokenHash(legacyToken), legacyID); err != nil {
		t.Fatal(err)
	}
	current := authCall(auth, http.MethodGet, nil, legacyToken, "")
	if current.Code != 200 {
		t.Fatalf("old Node opaque token failed: %d %s", current.Code, current.Body.String())
	}
	login := authCall(auth, http.MethodPost, map[string]string{"action": "login", "email": legacyEmail, "password": "Integration-only-9347!"}, "", "")
	if login.Code != 200 {
		t.Fatalf("old Node password failed: %d %s", login.Code, login.Body.String())
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO training_sessions(id,owner_key,rule_ids,section_ids,scene,custom_scene,provider,expires_at,question_count) VALUES($1,$2,ARRAY[2],ARRAY[]::text[],'work','','bank',now()+interval '7 days',0)`, sessionID, "guest:"+tokenHash(guest)); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(ctx, "DELETE FROM training_sessions WHERE id=$1", sessionID)
	registration := authCall(auth, http.MethodPost, map[string]string{"action": "register", "email": newEmail, "password": "Registration-only-123!", "name": "Native test"}, "", guest)
	if registration.Code != 200 {
		t.Fatalf("registration failed: %d %s", registration.Code, registration.Body.String())
	}
	var registered struct {
		User      User      `json:"user"`
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err = json.Unmarshal(registration.Body.Bytes(), &registered); err != nil {
		t.Fatal(err)
	}
	if !validOpaqueToken(registered.Token) || !registered.ExpiresAt.After(time.Now()) {
		t.Fatal("missing mobile token")
	}
	var owner string
	if err = db.QueryRowContext(ctx, "SELECT owner_key FROM training_sessions WHERE id=$1", sessionID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "user:"+registered.User.ID {
		t.Fatal("guest history not claimed")
	}
	if authCall(auth, http.MethodGet, nil, registered.Token, "").Code != 200 {
		t.Fatal("native Bearer login failed")
	}
	cookieLogin := httptest.NewRequest(http.MethodGet, "/api/auth", nil)
	cookieLogin.AddCookie(&http.Cookie{Name: "grammar_auth", Value: registered.Token})
	browser, err := auth.Identity(httptest.NewRecorder(), cookieLogin)
	if err != nil || browser.User == nil || browser.User.ID != registered.User.ID {
		t.Fatal("browser cookie login failed")
	}
	duplicate := authCall(auth, http.MethodPost, map[string]string{"action": "register", "email": newEmail, "password": "Registration-only-123!", "name": "Duplicate"}, "", "")
	if duplicate.Code != 409 {
		t.Fatalf("duplicate account status: %d", duplicate.Code)
	}
	if authCall(auth, http.MethodPost, map[string]string{"action": "logout"}, registered.Token, "").Code != 200 {
		t.Fatal("logout failed")
	}
	if authCall(auth, http.MethodGet, nil, registered.Token, "").Code != 401 {
		t.Fatal("revoked token still accepted")
	}
}
