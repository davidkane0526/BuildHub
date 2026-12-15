package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPanelAuthenticationAndJobControls(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := openStore(ctx, filepath.Join(dir, "buildhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &remoteScheduler{
		db: db, stateDir: dir, box: &instabox{}, profiles: map[string]projectProfile{"dkts": {Targets: map[string]targetProfile{"android": {}}}},
	}
	wake := make(chan struct{}, 1)
	origin := "https://buildhub.example.test"
	key := strings.Repeat("a", 64)
	p, err := newPanel(db, s, wake, api(db, wake, s, "instabox"), origin, key)
	if err != nil {
		t.Fatal(err)
	}
	handler := p.routes()

	request := func(method, path, from string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, strings.NewReader(form.Encode()))
		if form != nil {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if from != "" {
			r.Header.Set("Origin", from)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	expect := func(w *httptest.ResponseRecorder, code int, contains string) {
		t.Helper()
		if w.Code != code || (contains != "" && !strings.Contains(w.Body.String(), contains)) {
			t.Fatalf("status %d (wanted %d), body missing %q: %s", w.Code, code, contains, w.Body.String())
		}
	}
	j, err := saveSubmission(ctx, db, submission{Project: "dkts", Target: "android", SourceType: "ref",
		CommitSHA: strings.Repeat("a", 40), RequestKey: "web-case"}, queued)
	if err != nil {
		t.Fatal(err)
	}
	detail := webRoot + "/jobs/" + j.ID
	expect(request(http.MethodGet, detail, "", nil, nil), 303, "")
	expect(request(http.MethodPost, detail+"/cancel", origin, nil, nil), 401, "")
	expect(request(http.MethodPost, webRoot+"/login", "https://other.example", url.Values{"token": {key}}, nil), 403, "")
	setupPage := request(http.MethodGet, webRoot+"/setup", "", nil, nil)
	expect(setupPage, 200, "设置 BuildHub 密码")
	password := "test-passphrase-only-123"
	expired := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10) + "-" + randomID()
	grantForm := url.Values{"password": {password}, "confirm": {password}, "grant": {expired + "." + p.digest("setup", expired)}}
	expect(request(http.MethodPost, webRoot+"/setup", origin, grantForm, nil), 401, "设置链接已失效")
	value := strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10) + "-" + randomID()
	grantForm.Set("grant", value+"."+p.digest("setup", value))
	grantForm.Set("confirm", "different passphrase")
	expect(request(http.MethodPost, webRoot+"/setup", origin, grantForm, nil), 400, "两次输入的密码不一致")
	grantForm.Set("confirm", password)
	expect(request(http.MethodPost, webRoot+"/setup", origin, grantForm, nil), 303, "")
	record, err := loadPassword(p.passwordPath)
	if err != nil || record == nil || strings.Contains(record.encoded, password) || !record.matches(password) {
		t.Fatalf("password was not persisted as a usable hash: %v", err)
	}
	if info, err := os.Stat(p.passwordPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected password file permissions: %v", err)
	}
	replay := request(http.MethodPost, webRoot+"/setup", origin, grantForm, nil)
	expect(replay, 303, "")
	if replay.Header().Get("Location") != webRoot+"/login" || len(replay.Result().Cookies()) != 0 {
		t.Fatal("enrollment link continued to work after setup")
	}
	expect(request(http.MethodPost, webRoot+"/login", origin, url.Values{"token": {key}}, nil), 401, "密码不正确")
	loginPage := request(http.MethodGet, webRoot+"/login", "", nil, nil)
	if loginPage.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatal("may suppress the Origin header on browser form POSTs")
	}
	signIn := request(http.MethodPost, webRoot+"/login", origin, url.Values{"password": {password}}, nil)
	expect(signIn, 303, "")
	cookies := signIn.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly ||
		cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Path != webRoot+"/" || cookies[0].Value == key {
		t.Fatalf("insecure session cookie attributes")
	}
	cookie := cookies[0]
	for _, page := range []string{webRoot + "/", webRoot + "/jobs", webRoot + "/projects", detail} {
		expect(request(http.MethodGet, page, "", nil, cookie), 200, "</html>")
	}
	form := url.Values{"csrf": {p.digest("form", strings.SplitN(cookie.Value, ".", 2)[0])}}
	expect(request(http.MethodPost, detail+"/cancel", "https://other.example", form, cookie), 403, "")
	expect(request(http.MethodPost, detail+"/cancel", origin, nil, cookie), 403, "")
	expect(request(http.MethodGet, detail+"/cancel", "", nil, cookie), 405, "")
	before, err := getDetail(ctx, db, j.ID)
	if err != nil || before.Status != queued {
		t.Fatalf("read-only or unauthorized requests changed task: %+v %v", before, err)
	}
	expect(request(http.MethodPost, detail+"/cancel", origin, form, cookie), 303, "")
	after, err := getDetail(ctx, db, j.ID)
	if err != nil || after.Status != cancelled {
		t.Fatalf("Web cancellation not visible in database: %+v %v", after, err)
	}
	retry := url.Values{"csrf": form["csrf"], "request_key": {"web-retry-case"}}
	first := request(http.MethodPost, detail+"/retry", origin, retry, cookie)
	expect(first, 303, "")
	second := request(http.MethodPost, detail+"/retry", origin, retry, cookie)
	expect(second, 303, "")
	if first.Header().Get("Location") == detail || first.Header().Get("Location") != second.Header().Get("Location") {
		t.Fatal("retry did not create a separate idempotent job")
	}
	retried, err := scanJob(db.QueryRow("SELECT " + jobColumns + " FROM jobs WHERE request_key='web-retry-case'"))
	if err != nil || retried.Status != queued || retried.CommitSHA != j.CommitSHA || retried.SourceType != j.SourceType {
		t.Fatalf("retry did not preserve source: %+v %v", retried, err)
	}
	windows := url.Values{"csrf": form["csrf"], "target": {"dkts/windows"}, "request_key": {"no-worker-web-test"}}
	expect(request(http.MethodPost, webRoot+"/jobs", origin, windows, cookie), 303, "")
	var status string
	if err := db.QueryRow("SELECT status FROM jobs WHERE request_key='no-worker-web-test'").Scan(&status); err != nil || status != noWorker {
		t.Fatalf("Windows Web submission status=%q err=%v", status, err)
	}
	changed := "replacement-passphrase-456"
	change := url.Values{"csrf": form["csrf"], "current": {"wrong"}, "password": {changed}, "confirm": {changed}}
	expect(request(http.MethodPost, webRoot+"/password", origin, change, cookie), 401, "当前密码不正确")
	change.Set("current", password)
	expect(request(http.MethodPost, webRoot+"/password", origin, change, cookie), 303, "")
	expect(request(http.MethodGet, webRoot+"/jobs", "", nil, cookie), 303, "")
	expect(request(http.MethodPost, webRoot+"/login", origin, url.Values{"password": {password}}, nil), 401, "密码不正确")
	expect(request(http.MethodPost, webRoot+"/login", origin, url.Values{"password": {changed}}, nil), 303, "")
}
