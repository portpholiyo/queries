package server

// Optional visitor accounts. Addresses are not verified, so an account only ever
// holds queries sent while signed in or added by their query id.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/portpholiyo/queries/internal/account"
	"github.com/portpholiyo/queries/internal/queryid"
	"github.com/portpholiyo/queries/internal/store"
)

// AccountStore is the persistence for accounts (implemented by *store.Store).
type AccountStore interface {
	CreateAccount(ctx context.Context, emailIndex, emailSealed []byte, passwordHash string) (int64, error)
	CountAccountsToday(ctx context.Context) (int, error)
	AccountByEmail(ctx context.Context, emailIndex []byte) (*store.Account, error)
	LoginFailed(ctx context.Context, id int64) error
	CreateSession(ctx context.Context, accountID int64, tokenHash []byte, ttl time.Duration) error
	SessionAccount(ctx context.Context, tokenHash []byte) (*store.Account, error)
	DeleteSession(ctx context.Context, tokenHash []byte) error
	SetPassword(ctx context.Context, accountID int64, passwordHash string) error
	DeleteAccount(ctx context.Context, accountID int64) error
	ClaimQuery(ctx context.Context, accountID int64, queryID string) error
	AccountQueries(ctx context.Context, accountID int64, before string, limit int) ([]store.QuerySummary, error)
}

const (
	accountPrefix = "/api/query/account/"
	sessionCookie = "pp_session"
	sessionTTL    = 30 * 24 * time.Hour
	pageSize      = 20

	msgBadLogin = "Wrong email or password."
	msgSignedIn = "Your session has ended. Please sign in again."
	msgFailed   = "Something went wrong. Please try again."
)

var accountRoutes = map[string]string{
	"register": http.MethodPost, "login": http.MethodPost, "logout": http.MethodPost,
	"password": http.MethodPost, "delete": http.MethodPost, "claim": http.MethodPost,
	"me": http.MethodGet, "queries": http.MethodGet,
}

func (s *Server) accountHandlers() {
	handlers := map[string]http.HandlerFunc{
		"register": s.register, "login": s.login, "logout": s.logout, "password": s.changePassword,
		"delete": s.deleteAccount, "claim": s.claim, "me": s.me, "queries": s.myQueries,
	}
	for name, method := range accountRoutes {
		s.mux.HandleFunc(method+" "+accountPrefix+name, handlers[name])
	}
}

type accountRequest struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	NewPassword string `json:"new_password"`
	Captcha     string `json:"captcha-response"`
	ID          string `json:"id"`
}

// allowedOrigin is required on every state-changing account request, which
// blocks cross-site requests that would ride on the session cookie.
func (s *Server) allowedOrigin(r *http.Request) bool {
	_, ok := s.origins[r.Header.Get("Origin")]
	return ok
}

// readAccount applies the rate limit and origin rule and decodes the JSON body.
func (s *Server) readAccount(w http.ResponseWriter, r *http.Request) (*accountRequest, bool) {
	if !s.auth.Allow(s.clientIP(r)) {
		w.Header().Set("Retry-After", "10")
		writeJSON(w, http.StatusTooManyRequests, errBody("Too many attempts. Please wait a moment."))
		return nil, false
	}
	if !s.allowedOrigin(r) {
		writeJSON(w, http.StatusForbidden, errBody("origin not allowed"))
		return nil, false
	}
	var in accountRequest
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if mt != "application/json" || dec.Decode(&in) != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeJSON(w, http.StatusBadRequest, errBody("Invalid request."))
		return nil, false
	}
	return &in, true
}

func (s *Server) humanCheck(ctx context.Context, w http.ResponseWriter, r *http.Request, token string) bool {
	ok, err := s.opts.Captcha.Verify(ctx, token, s.clientIP(r))
	if err != nil {
		slog.Error("captcha unavailable", "err", err)
		writeJSON(w, http.StatusBadGateway, errBody("Could not verify you're human right now. Please try again."))
		return false
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, errBody("Human check failed. Please reload the page and try again."))
	}
	return ok
}

func serverError(w http.ResponseWriter, what string, err error) {
	slog.Error(what+" failed", "err", err)
	writeJSON(w, http.StatusInternalServerError, errBody(msgFailed))
}

// session returns the signed-in account, store.ErrNotFound if there is none.
func (s *Server) session(ctx context.Context, r *http.Request) (*store.Account, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, store.ErrNotFound
	}
	return s.opts.Accounts.SessionAccount(ctx, account.HashToken(c.Value))
}

// requireSession writes the response itself when nobody is signed in.
func (s *Server) requireSession(ctx context.Context, w http.ResponseWriter, r *http.Request) (*store.Account, bool) {
	a, err := s.session(ctx, r)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusUnauthorized, errBody(msgSignedIn))
		return nil, false
	}
	if err != nil {
		serverError(w, "session lookup", err)
		return nil, false
	}
	return a, true
}

func (s *Server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/api/query", MaxAge: maxAge,
		HttpOnly: true, Secure: !s.opts.InsecureCookie, SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) startSession(ctx context.Context, w http.ResponseWriter, accountID int64, email string, status int) {
	token, hash, err := account.NewToken()
	if err == nil {
		err = s.opts.Accounts.CreateSession(ctx, accountID, hash, sessionTTL)
	}
	if err != nil {
		serverError(w, "create session", err)
		return
	}
	s.setCookie(w, token, int(sessionTTL.Seconds()))
	writeJSON(w, status, map[string]string{"email": email})
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readAccount(w, r)
	if !ok {
		return
	}
	email, err := account.NormalizeEmail(in.Email)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody("Please enter a valid email address."))
		return
	}
	if msg := account.CheckPassword(in.Password, email); msg != "" {
		writeJSON(w, http.StatusBadRequest, errBody(msg))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if !s.humanCheck(ctx, w, r, in.Captcha) {
		return
	}
	if n, err := s.opts.Accounts.CountAccountsToday(ctx); err != nil {
		serverError(w, "count accounts", err)
		return
	} else if n >= s.opts.AccountCap {
		writeJSON(w, http.StatusTooManyRequests, errBody("Too many new accounts today. Please try again tomorrow."))
		return
	}
	hash, err := s.hasher.Hash(ctx, in.Password)
	if err != nil {
		serverError(w, "hash password", err)
		return
	}
	id, err := s.opts.Accounts.CreateAccount(ctx, s.opts.Vault.Index(email), s.opts.Vault.Seal(email), hash)
	if errors.Is(err, store.ErrEmailTaken) {
		writeJSON(w, http.StatusConflict, errBody("An account with this email already exists. Try signing in."))
		return
	}
	if err != nil {
		serverError(w, "create account", err)
		return
	}
	slog.Info("account created")
	s.startSession(ctx, w, id, email, http.StatusCreated)
}

// checkPassword verifies a password for an account that may not exist (nil),
// counting failures. It writes the response when the password is not accepted.
func (s *Server) checkPassword(ctx context.Context, w http.ResponseWriter, a *store.Account, password, wrong string) bool {
	if a != nil && time.Now().Before(a.LockedUntil) {
		writeJSON(w, http.StatusTooManyRequests, errBody("Too many failed attempts. Please try again later."))
		return false
	}
	stored := ""
	if a != nil {
		stored = a.PasswordHash
	}
	if len(password) > 4*account.MaxPassword {
		password, stored = "", ""
	}
	ok, err := s.hasher.Verify(ctx, password, stored)
	if err != nil {
		serverError(w, "verify password", err)
		return false
	}
	if !ok {
		if a != nil {
			if err := s.opts.Accounts.LoginFailed(ctx, a.ID); err != nil {
				serverError(w, "record failed login", err)
				return false
			}
		}
		// 403, not 401: 401 tells the page that the session has ended.
		writeJSON(w, http.StatusForbidden, errBody(wrong))
	}
	return ok
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readAccount(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if !s.humanCheck(ctx, w, r, in.Captcha) {
		return
	}
	var a *store.Account
	email, err := account.NormalizeEmail(in.Email)
	if err == nil {
		a, err = s.opts.Accounts.AccountByEmail(ctx, s.opts.Vault.Index(email))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			serverError(w, "account lookup", err)
			return
		}
	}
	if !s.checkPassword(ctx, w, a, in.Password, msgBadLogin) {
		return
	}
	s.startSession(ctx, w, a.ID, email, http.StatusOK)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.readAccount(w, r); !ok {
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := s.opts.Accounts.DeleteSession(r.Context(), account.HashToken(c.Value)); err != nil {
			serverError(w, "sign out", err)
			return
		}
	}
	s.setCookie(w, "", -1)
	writeJSON(w, http.StatusOK, map[string]string{"status": "signed out"})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readAccount(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	a, ok := s.requireSession(ctx, w, r)
	if !ok {
		return
	}
	email, err := s.opts.Vault.Open(a.EmailSealed, a.EmailIndex)
	if err != nil {
		serverError(w, "open email", err)
		return
	}
	if msg := account.CheckPassword(in.NewPassword, email); msg != "" {
		writeJSON(w, http.StatusBadRequest, errBody(msg))
		return
	}
	if !s.checkPassword(ctx, w, a, in.Password, "Your current password is wrong.") {
		return
	}
	hash, err := s.hasher.Hash(ctx, in.NewPassword)
	if err == nil {
		err = s.opts.Accounts.SetPassword(ctx, a.ID, hash)
	}
	if err != nil {
		serverError(w, "change password", err)
		return
	}
	s.startSession(ctx, w, a.ID, email, http.StatusOK) // every other session has ended
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readAccount(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	a, ok := s.requireSession(ctx, w, r)
	if !ok || !s.checkPassword(ctx, w, a, in.Password, "Your password is wrong.") {
		return
	}
	if err := s.opts.Accounts.DeleteAccount(ctx, a.ID); err != nil {
		serverError(w, "delete account", err)
		return
	}
	slog.Info("account deleted")
	s.setCookie(w, "", -1)
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readAccount(w, r)
	if !ok {
		return
	}
	a, ok := s.requireSession(r.Context(), w, r)
	if !ok {
		return
	}
	err := store.ErrNotFound
	if id, valid := queryid.Normalize(in.ID); valid {
		err = s.opts.Accounts.ClaimQuery(r.Context(), a.ID, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("We couldn't add that query ID. Check it and try again."))
		return
	}
	if err != nil {
		serverError(w, "claim query", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "added"})
}

// me reports who is signed in; "nobody" is a normal answer, not an error.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	a, err := s.session(r.Context(), r)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{"email": nil})
		return
	}
	if err != nil {
		serverError(w, "session lookup", err)
		return
	}
	email, err := s.opts.Vault.Open(a.EmailSealed, a.EmailIndex)
	if err != nil {
		serverError(w, "open email", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"email": email})
}

type summaryJSON struct {
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
	Preview string    `json:"preview"`
	Status  string    `json:"status"`
}

func (s *Server) myQueries(w http.ResponseWriter, r *http.Request) {
	if !s.track.Allow(s.clientIP(r)) {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusTooManyRequests, errBody("Too many requests. Please slow down."))
		return
	}
	a, ok := s.requireSession(r.Context(), w, r)
	if !ok {
		return
	}
	before := ""
	if v := r.URL.Query().Get("before"); v != "" {
		id, valid := queryid.Normalize(v)
		if !valid {
			writeJSON(w, http.StatusBadRequest, errBody("Invalid request."))
			return
		}
		before = id
	}
	list, err := s.opts.Accounts.AccountQueries(r.Context(), a.ID, before, pageSize+1)
	if err != nil {
		serverError(w, "list queries", err)
		return
	}
	more := len(list) > pageSize
	if more {
		list = list[:pageSize]
	}
	out := make([]summaryJSON, 0, len(list))
	for _, q := range list {
		status := "waiting"
		if q.Replied {
			status = "replied"
		}
		out = append(out, summaryJSON{ID: q.ID, At: q.CreatedAt, Preview: q.Preview, Status: status})
	}
	writeJSON(w, http.StatusOK, map[string]any{"queries": out, "more": more})
}
