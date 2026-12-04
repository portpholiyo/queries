package server

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/portpholiyo/queries/internal/account"
	"github.com/portpholiyo/queries/internal/store"
)

type fakeAccounts struct {
	byIndex  map[string]*store.Account
	sessions map[string]int64
	claimed  map[string]int64
	failed   int
}

func (f *fakeAccounts) CreateAccount(_ context.Context, idx, sealed []byte, hash string) (int64, error) {
	if f.byIndex[string(idx)] != nil {
		return 0, store.ErrEmailTaken
	}
	id := int64(len(f.byIndex) + 1)
	f.byIndex[string(idx)] = &store.Account{ID: id, EmailIndex: idx, EmailSealed: sealed, PasswordHash: hash}
	return id, nil
}
func (f *fakeAccounts) CountAccountsToday(context.Context) (int, error) { return len(f.byIndex), nil }
func (f *fakeAccounts) AccountByEmail(_ context.Context, idx []byte) (*store.Account, error) {
	if a := f.byIndex[string(idx)]; a != nil {
		return a, nil
	}
	return nil, store.ErrNotFound
}
func (f *fakeAccounts) LoginFailed(context.Context, int64) error { f.failed++; return nil }
func (f *fakeAccounts) CreateSession(_ context.Context, id int64, h []byte, _ time.Duration) error {
	f.sessions[string(h)] = id
	return nil
}
func (f *fakeAccounts) SessionAccount(_ context.Context, h []byte) (*store.Account, error) {
	for _, a := range f.byIndex {
		if a.ID == f.sessions[string(h)] {
			return a, nil
		}
	}
	return nil, store.ErrNotFound
}
func (f *fakeAccounts) DeleteSession(_ context.Context, h []byte) error {
	delete(f.sessions, string(h))
	return nil
}
func (f *fakeAccounts) SetPassword(_ context.Context, id int64, hash string) error {
	for _, a := range f.byIndex {
		if a.ID == id {
			a.PasswordHash = hash
		}
	}
	clear(f.sessions)
	return nil
}
func (f *fakeAccounts) DeleteAccount(_ context.Context, id int64) error {
	for k, a := range f.byIndex {
		if a.ID == id {
			delete(f.byIndex, k)
		}
	}
	return nil
}
func (f *fakeAccounts) ClaimQuery(_ context.Context, a int64, q string) error {
	if owner, ok := f.claimed[q]; ok && owner != a {
		return store.ErrNotFound
	}
	f.claimed[q] = a
	return nil
}
func (f *fakeAccounts) AccountQueries(context.Context, int64, string, int) ([]store.QuerySummary, error) {
	return []store.QuerySummary{{ID: "Q-AAAAA-BBBBB", Preview: "hi", Replied: true}}, nil
}

func newAccountServer(t *testing.T) (*Server, *fakeAccounts, *fakeStore) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	v, err := account.NewVault(strings.Repeat("11", 32), strings.Repeat("22", 32))
	if err != nil {
		t.Fatal(err)
	}
	fa := &fakeAccounts{byIndex: map[string]*store.Account{}, sessions: map[string]int64{}, claimed: map[string]int64{}}
	fs := &fakeStore{}
	return New(ctx, Options{
		Store: fs, Captcha: fakeCaptcha{true}, IPSalt: "0123456789abcdef",
		AllowedOrigins: []string{"https://example.com"}, DailyCap: 5, MaxMessageChars: 100, MaxImages: 2,
		MaxImageBytes: 1 << 10, Accounts: fa, Vault: v,
	}), fa, fs
}

func call(s *Server, method, route, body, origin string, c *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, accountPrefix+route, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

const site = "https://example.com"
const creds = `{"email":"A@Example.com","password":"correct horse battery"}`

func TestAccountFlow(t *testing.T) {
	s, fa, _ := newAccountServer(t)
	w := call(s, "POST", "register", creds, site, nil)
	if w.Code != 201 || len(w.Result().Cookies()) != 1 {
		t.Fatal(w.Code, w.Body)
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/api/query" {
		t.Errorf("weak cookie: %+v", c)
	}
	if w := call(s, "POST", "register", creds, site, nil); w.Code != 409 {
		t.Error("duplicate", w.Code)
	}
	if w := call(s, "GET", "me", "", "", c); !strings.Contains(w.Body.String(), `"a@example.com"`) {
		t.Error("me", w.Body)
	}
	if w := call(s, "GET", "me", "", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "null") {
		t.Error("anonymous me", w.Code, w.Body)
	}
	if w := call(s, "GET", "queries", "", "", nil); w.Code != 401 {
		t.Error("anonymous list", w.Code)
	}
	if w := call(s, "GET", "queries", "", "", c); !strings.Contains(w.Body.String(), `"replied"`) {
		t.Error("list", w.Body)
	}
	if w := call(s, "POST", "claim", `{"id":"q-aaaaa-bbbbb"}`, site, c); w.Code != 200 || fa.claimed["Q-AAAAA-BBBBB"] != 1 {
		t.Error("claim", w.Code, w.Body)
	}

	wrong := call(s, "POST", "login", `{"email":"a@example.com","password":"nope nope nope"}`, site, nil)
	unknown := call(s, "POST", "login", `{"email":"z@example.com","password":"nope nope nope"}`, site, nil)
	if wrong.Code != 403 || unknown.Code != 403 || wrong.Body.String() != unknown.Body.String() || fa.failed != 1 {
		t.Error("login failures differ", wrong.Code, unknown.Code, fa.failed)
	}
	if w := call(s, "POST", "login", creds, site, nil); w.Code != 200 {
		t.Error("login", w.Code, w.Body)
	}
	fa.byIndex[string(s.opts.Vault.Index("a@example.com"))].LockedUntil = time.Now().Add(time.Minute)
	if w := call(s, "POST", "login", creds, site, nil); w.Code != 429 {
		t.Error("locked account signed in", w.Code)
	}
	fa.byIndex[string(s.opts.Vault.Index("a@example.com"))].LockedUntil = time.Time{}

	w = call(s, "POST", "password", `{"password":"correct horse battery","new_password":"another fine passphrase"}`, site, c)
	if w.Code != 200 {
		t.Fatal("password", w.Code, w.Body)
	}
	if got := call(s, "GET", "queries", "", "", c); got.Code != 401 {
		t.Error("old session survived", got.Code)
	}
	c = w.Result().Cookies()[0]
	if w := call(s, "POST", "delete", `{"password":"correct horse battery"}`, site, c); w.Code != 403 {
		t.Error("deleted with the old password", w.Code)
	}
	if w := call(s, "POST", "delete", `{"password":"another fine passphrase"}`, site, c); w.Code != 200 || len(fa.byIndex) != 0 {
		t.Error("delete", w.Code, w.Body)
	}
}

func TestAccountRequestRules(t *testing.T) {
	s, fa, _ := newAccountServer(t)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no origin":      call(s, "POST", "register", creds, "", nil),
		"foreign origin": call(s, "POST", "register", creds, "https://evil.example", nil),
		"bad email":      call(s, "POST", "register", `{"email":"a@b","password":"correct horse battery"}`, site, nil),
		"weak password":  call(s, "POST", "register", `{"email":"a@b.com","password":"short"}`, site, nil),
		"not json":       call(s, "POST", "register", "email=a", site, nil),
	} {
		if w.Code < 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(fa.byIndex) != 0 {
		t.Error("account created by a refused request")
	}
	w := call(s, "GET", "me", "", site, nil)
	if w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Error("credentials not allowed for the site")
	}
}

func TestSaveQueryToAccount(t *testing.T) {
	s, _, fs := newAccountServer(t)
	c := call(s, "POST", "register", creds, site, nil).Result().Cookies()[0]
	send := func(save bool, c *http.Cookie) int {
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		_ = m.WriteField("message", "hello")
		_ = m.WriteField("captcha-response", "t")
		if save {
			_ = m.WriteField("save", "1")
		}
		_ = m.Close()
		r := httptest.NewRequest("POST", "/api/query", &b)
		r.Header.Set("Content-Type", m.FormDataContentType())
		r.Header.Set("Origin", site)
		if c != nil {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if code := send(true, c); code != 201 || fs.created[0].AccountID != 1 {
		t.Fatal("not saved to account", code)
	}
	if code := send(false, c); code != 201 || fs.created[1].AccountID != 0 {
		t.Fatal("saved without being asked", code)
	}
	if code := send(true, nil); code != 401 || len(fs.created) != 2 {
		t.Fatal("ended session must be reported", code)
	}
	var v map[string]any
	if err := json.Unmarshal(call(s, "GET", "me", "", "", c).Body.Bytes(), &v); err != nil || v["email"] != "a@example.com" {
		t.Error(v, err)
	}
}
