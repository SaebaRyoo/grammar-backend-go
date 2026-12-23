package grammar

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/scrypt"
)

const authLifetime = 30 * 24 * time.Hour
const guestLifetime = 365 * 24 * time.Hour

type sessionScope struct {
	cookieName string
	cookiePath string
	keyPrefix  string
}

var learnerSession = sessionScope{cookieName: "grammar_auth", cookiePath: "/"}
var adminSession = sessionScope{cookieName: "grammar_admin_auth", cookiePath: "/api/v1/admin", keyPrefix: "admin:"}

// Learner keys keep their existing format. Admin tokens have a separate
// namespace for issuance, lookup and revocation, including Bearer requests.
func (scope sessionScope) tokenKey(token string) string {
	return scope.keyPrefix + tokenHash(token)
}

type loginAttempt struct {
	Count int
	Reset time.Time
}

type Auth struct {
	Store         *Store
	SecureCookies bool
	mu            sync.Mutex
	attempts      map[string]loginAttempt
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newOpaqueToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func validOpaqueToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

func (scope sessionScope) requestToken(r *http.Request) (string, bool) {
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		fields := strings.Fields(authorization)
		if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") {
			return fields[1], true
		}
		return "", true
	}
	if cookie, err := r.Cookie(scope.cookieName); err == nil {
		return cookie.Value, false
	}
	return "", false
}

func guestRequestToken(r *http.Request) string {
	if token := r.Header.Get("X-Guest-Token"); token != "" {
		return token
	}
	if cookie, err := r.Cookie("grammar_guest"); err == nil {
		return cookie.Value
	}
	return ""
}

func (a *Auth) setCookie(w http.ResponseWriter, name, value, path string, expires time.Time, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: path, HttpOnly: true, Secure: a.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: maxAge, Expires: expires})
}

func (a *Auth) currentUser(r *http.Request, scope sessionScope) (*User, error) {
	token, bearer := scope.requestToken(r)
	if validOpaqueToken(token) {
		var user User
		err := a.Store.orm().QueryRowContext(r.Context(), `
			SELECT u.id,u.email,u.name,m.user_id IS NOT NULL FROM auth_sessions s
			JOIN app_users u ON u.id=s.user_id LEFT JOIN admin_members m ON m.user_id=u.id
			WHERE s.token_hash=$1 AND s.expires_at>now()`, scope.tokenKey(token)).Scan(&user.ID, &user.Email, &user.Name, &user.IsAdmin)
		if err == nil {
			return &user, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if bearer {
		return nil, &APIError{Status: http.StatusUnauthorized, Message: "Your access token has expired or is invalid. Please log in again."}
	}
	return nil, nil
}

// Identity retains the Node cookie/token format and also accepts opaque Bearer
// tokens and a guest header, allowing native clients to use the same API.
func (a *Auth) Identity(w http.ResponseWriter, r *http.Request) (Identity, error) {
	user, err := a.currentUser(r, learnerSession)
	if err != nil {
		return Identity{}, err
	}
	if user != nil {
		return Identity{Owner: "user:" + user.ID, User: user}, nil
	}
	guest := guestRequestToken(r)
	if guest != "" && !validOpaqueToken(guest) && r.Header.Get("X-Guest-Token") != "" {
		return Identity{}, &APIError{Status: http.StatusBadRequest, Message: "Invalid guest token."}
	}
	if !validOpaqueToken(guest) {
		var err error
		guest, err = newOpaqueToken()
		if err != nil {
			return Identity{}, err
		}
		a.setCookie(w, "grammar_guest", guest, "/", time.Now().Add(guestLifetime), int(guestLifetime.Seconds()))
	}
	w.Header().Set("X-Guest-Token", guest)
	return Identity{Owner: "guest:" + tokenHash(guest)}, nil
}

func passwordHash(password string) (string, error) {
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		return "", err
	}
	salt := hex.EncodeToString(saltBytes)
	derived, err := scrypt.Key([]byte(password), []byte(salt), 16384, 8, 1, 64)
	if err != nil {
		return "", err
	}
	return salt + ":" + hex.EncodeToString(derived), nil
}

// Node's crypto.scrypt uses the hex salt as UTF-8 text, not decoded salt bytes.
func passwordMatches(password, encoded string) bool {
	parts := strings.Split(encoded, ":")
	salt, expected := "0123456789abcdef", make([]byte, 64)
	valid := false
	if len(parts) == 2 && len(parts[0]) >= 8 && len(parts[0]) <= 128 {
		if raw, err := hex.DecodeString(parts[1]); err == nil && len(raw) == 64 {
			salt, expected, valid = parts[0], raw, true
		}
	}
	actual, err := scrypt.Key([]byte(password), []byte(salt), 16384, 8, 1, 64)
	return err == nil && subtle.ConstantTimeCompare(actual, expected) == 1 && valid
}

func jsStringLength(value string) int { return len(utf16.Encode([]rune(value))) }

func validEmail(value string) bool {
	if len(value) > 254 || value == "" {
		return false
	}
	parsed, err := mail.ParseAddress(value)
	return err == nil && parsed.Address == value && strings.Contains(value, "@")
}

func (a *Auth) allowAttempt(email string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.attempts == nil {
		a.attempts = make(map[string]loginAttempt)
	}
	for key, attempt := range a.attempts {
		if !attempt.Reset.After(now) {
			delete(a.attempts, key)
		}
	}
	previous, exists := a.attempts[email]
	if exists && previous.Count >= 10 {
		return false
	}
	if !exists {
		// Keep the in-process throttle bounded even with many unique emails.
		if len(a.attempts) >= 10000 {
			return false
		}
		previous.Reset = now.Add(15 * time.Minute)
	}
	previous.Count++
	a.attempts[email] = previous
	return true
}

func (a *Auth) clearAttempts(email string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.attempts, email)
}

func (a *Auth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		identity, err := a.Identity(w, r)
		if err != nil {
			WriteError(w, err)
			return
		}
		result := map[string]any{"user": identity.User}
		if identity.User == nil {
			result["guestToken"] = w.Header().Get("X-Guest-Token")
		}
		WriteJSON(w, http.StatusOK, result)
		return
	}
	if r.Method != http.MethodPost {
		WriteError(w, &APIError{Status: http.StatusMethodNotAllowed, Message: "Method not allowed."})
		return
	}
	a.changeSession(w, r, learnerSession)
}

func (a *Auth) changeSession(w http.ResponseWriter, r *http.Request, scope sessionScope) {
	var input struct {
		Action   string `json:"action"`
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if input.Action == "logout" {
		token, _ := scope.requestToken(r)
		if validOpaqueToken(token) {
			if _, err := a.Store.orm().ExecContext(r.Context(), "DELETE FROM auth_sessions WHERE token_hash=$1", scope.tokenKey(token)); err != nil {
				WriteError(w, err)
				return
			}
		}
		a.setCookie(w, scope.cookieName, "", scope.cookiePath, time.Unix(1, 0), -1)
		WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	input.Name = strings.TrimSpace(input.Name)
	if scope == adminSession && input.Action != "login" {
		WriteError(w, &APIError{Status: http.StatusBadRequest, Message: "管理端仅支持登录或退出。"})
		return
	}
	if (input.Action != "register" && input.Action != "login") || !validEmail(input.Email) || jsStringLength(input.Password) < 8 || jsStringLength(input.Password) > 128 || (input.Action == "register" && (input.Name == "" || jsStringLength(input.Name) > 80)) {
		WriteError(w, &APIError{Status: http.StatusBadRequest, Message: "Enter a valid email and a password of 8–128 characters, and complete the required fields."})
		return
	}
	if !a.allowAttempt(scope.keyPrefix+input.Email, time.Now()) {
		WriteError(w, &APIError{Status: http.StatusTooManyRequests, Message: "Too many attempts. Please wait 15 minutes."})
		return
	}
	user, token, expires, err := a.authenticate(r.Context(), scope, input.Action, input.Email, input.Password, input.Name, guestRequestToken(r))
	if err != nil {
		WriteError(w, err)
		return
	}
	a.clearAttempts(scope.keyPrefix + input.Email)
	a.setCookie(w, scope.cookieName, token, scope.cookiePath, expires, int(authLifetime.Seconds()))
	if scope == adminSession {
		WriteJSON(w, http.StatusOK, map[string]any{"user": user})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"user": user, "token": token, "expiresAt": expires})
}

func (a *Auth) authenticate(ctx context.Context, scope sessionScope, action, email, password, name, guest string) (User, string, time.Time, error) {
	tx, err := a.Store.beginORM(ctx)
	if err != nil {
		return User{}, "", time.Time{}, err
	}
	defer tx.Rollback()
	var user User
	if action == "register" {
		encoded, err := passwordHash(password)
		if err != nil {
			return User{}, "", time.Time{}, err
		}
		user = User{ID: NewID(), Email: email, Name: name}
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_users(id,email,name,password_hash) VALUES($1,$2,$3,$4)", user.ID, user.Email, user.Name, encoded); err != nil {
			var state interface{ SQLState() string }
			if errors.As(err, &state) && state.SQLState() == "23505" {
				return User{}, "", time.Time{}, &APIError{Status: http.StatusConflict, Message: "An account with this email already exists."}
			}
			return User{}, "", time.Time{}, err
		}
	} else {
		var encoded string
		err := tx.QueryRowContext(ctx, `SELECT u.id,u.email,u.name,u.password_hash,m.user_id IS NOT NULL
			FROM app_users u LEFT JOIN admin_members m ON m.user_id=u.id WHERE u.email=$1`, email).Scan(&user.ID, &user.Email, &user.Name, &encoded, &user.IsAdmin)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return User{}, "", time.Time{}, err
		}
		matched := passwordMatches(password, encoded)
		if err != nil || !matched {
			return User{}, "", time.Time{}, &APIError{Status: http.StatusUnauthorized, Message: "Email or password is incorrect."}
		}
	}
	if scope == adminSession && !user.IsAdmin {
		return User{}, "", time.Time{}, &APIError{Status: http.StatusForbidden, Message: "当前账号没有管理权限。"}
	}
	token, err := newOpaqueToken()
	if err != nil {
		return User{}, "", time.Time{}, err
	}
	expires := time.Now().UTC().Add(authLifetime)
	if _, err = tx.ExecContext(ctx, "INSERT INTO auth_sessions(token_hash,user_id,expires_at) VALUES($1,$2,$3)", scope.tokenKey(token), user.ID, expires); err != nil {
		return User{}, "", time.Time{}, err
	}
	if scope == learnerSession && validOpaqueToken(guest) {
		accountOwner, guestOwner := "user:"+user.ID, "guest:"+tokenHash(guest)
		if _, err = tx.ExecContext(ctx, "UPDATE ai_jobs SET owner_key=$1 WHERE owner_key=$2", accountOwner, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE vocabulary_practices SET owner_key=$1 WHERE owner_key=$2", accountOwner, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE expression_practices SET owner_key=$1 WHERE owner_key=$2", accountOwner, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE billing_quotes SET owner_key=$1,user_id=$2 WHERE owner_key=$3", accountOwner, user.ID, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE billing_runs SET owner_key=$1,user_id=$2 WHERE owner_key=$3", accountOwner, user.ID, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE billing_ledger SET owner_key=$1 WHERE owner_key=$2", accountOwner, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE analytics_web_events SET owner_key=$1 WHERE owner_key=$2", accountOwner, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE training_sessions SET owner_key=$1,user_id=$2 WHERE owner_key=$3", accountOwner, user.ID, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
		if _, err = tx.ExecContext(ctx, `
			WITH moved AS (
				DELETE FROM lesson_check_attempts WHERE owner_key = $2
				RETURNING attempt_id, section_id, choice, answered_at
			)
			INSERT INTO lesson_check_attempts (owner_key, attempt_id, section_id, choice, answered_at)
			SELECT $1, attempt_id, section_id, choice, answered_at FROM moved
			ON CONFLICT (owner_key, attempt_id) DO NOTHING`, accountOwner, guestOwner); err != nil {
			return User{}, "", time.Time{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return User{}, "", time.Time{}, err
	}
	return user, token, expires, nil
}
