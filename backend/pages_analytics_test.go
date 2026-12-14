package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPagesAnalytics(t *testing.T) {
	app = testApp(t)
	old := cfg.PublicURL
	t.Cleanup(func() { cfg.PublicURL = old })
	cfg.PublicURL = "https://mqtt.fjrcn.cn"
	h := routes()
	view := `{"visitor":"0123456789abcdef0123456789abcdef","session":"abcdef0123456789abcdef0123456789","event":"pageview","page":"/en/downloads/daikin-g3/","referrer":"github.com","screen":"mobile"}`
	click := strings.Replace(view, `"pageview"`, `"download","version":"v1.1.1-beta.3","variant":"mi-home","kind":"signed"`, 1)
	post := func(payload, origin string, expected int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/analytics/pages", strings.NewReader(payload))
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("POST %d, want %d: %s", w.Code, expected, w.Body.String())
		}
		if expected == 204 && (w.Header().Get("Access-Control-Allow-Origin") != pagesOrigin || w.Header().Get("Access-Control-Allow-Credentials") != "") {
			t.Fatal(w.Header())
		}
	}
	post(view, "https://example.org", 403)
	for _, bad := range []string{strings.Replace(view, "github.com", "127.0.0.1", 1), strings.Replace(view, "daikin-g3/", "daikin-g3/?test=x", 1), strings.Replace(click, "mi-home", "other", 1), strings.Replace(click, "signed", "sha256", 1), strings.Replace(click, "/en/downloads/daikin-g3/", "/", 1)} {
		post(bad, pagesOrigin, 400)
	}
	post(view, pagesOrigin, 204)
	post(strings.Replace(view, "/en/", "/", 1), pagesOrigin, 204)
	post(click, pagesOrigin, 204)
	post(click, pagesOrigin, 204)
	post(strings.Replace(view, "0123456789ab", "888888888888", 1), pagesOrigin, 204)
	var n int
	if err := app.store.QueryRow("SELECT count(*) FROM analytics_events").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	const path = "/api/admin/analytics/pages?days=7"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	login := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"username":"alice","password":"secret123"}`))
	login.Header.Set("Origin", cfg.PublicURL)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, login)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	get := func(path string, code int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(w.Result().Cookies()[0])
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != code {
			t.Fatalf("GET %d want %d: %s", res.Code, code, res.Body)
		}
		return res
	}
	get(path, 403)
	if _, err := app.store.Exec("INSERT INTO user_roles(username,role) VALUES('alice','admin')"); err != nil {
		t.Fatal(err)
	}
	get("/api/admin/analytics/pages?days=8", 400)
	var stats struct {
		Pageviews, Visitors, Clicks, Downloaders int
		Devices                                  []pagesDevice
		Versions                                 []metricRow
	}
	res := get(path, 200)
	if err := json.Unmarshal(res.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Pageviews != 3 || stats.Visitors != 2 || stats.Clicks != 2 || stats.Downloaders != 1 || len(stats.Devices) != 1 || stats.Devices[0] != (pagesDevice{"daikin-g3", 2, 1}) || len(stats.Versions) != 1 || stats.Versions[0].Count != 2 {
		t.Fatal(res.Body.String())
	}
	now := time.Date(2026, 12, 14, 16, 1, 0, 0, time.UTC)
	if pagesStart(now, 1) != now.Unix()-60 {
		t.Fatal("expected midnight in China")
	}
	if _, err := app.store.Exec("UPDATE pages_events SET ts=?", pagesStart(now, 90)-1); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := archivePages(now); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.store.QueryRow("SELECT COUNT(*) FROM pages_daily WHERE views=3 AND visitors=2 AND downloaders=1").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := app.store.QueryRow("SELECT count(*) FROM pages_events").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	cfg.PublicURL = "https://mqtt.fjrcn.com"
	post(view, pagesOrigin, 403)
	get(path, 404)
}
