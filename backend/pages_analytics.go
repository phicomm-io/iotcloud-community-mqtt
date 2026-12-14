package main

import (
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/oschwald/maxminddb-golang"
)

const pagesOrigin = "https://phicomm-io.github.io"

var pagesZone = time.FixedZone("UTC+8", 8*3600)
var pagesPath = regexp.MustCompile(`^/(?:(?:en/)?(?:(?:community|docs|demos|downloads)/|downloads/(tc1|m1|a1|s30|daikin|daikin-g1|daikin-g3)/)?|guides/(?:en/)?(?:[a-z0-9-]{1,96}\.html)?)$`)
var pagesHost = regexp.MustCompile(`^[a-z0-9-]+(?:\.[a-z0-9-]+)+$`)
var pagesVersion = regexp.MustCompile(`^v[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}(-(rc|beta|alpha)(\.[0-9]{1,4})?)?$`)
var pagesBot = regexp.MustCompile(`(?i)bot|crawler|spider|lighthouse`)

func pagesEnabled() bool {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return strings.TrimRight(cfg.PublicURL, "/") == "https://mqtt.fjrcn.cn"
}

var pagesGeo *maxminddb.Reader

func openPagesGeo(path string) {
	db, err := maxminddb.Open(path)
	if err != nil {
		log.Printf("website region lookup disabled: %v", err)
		return
	}
	pagesGeo = db
}

func pagesCountry(r *http.Request) string {
	if pagesGeo == nil {
		return ""
	}
	var record struct {
		Country struct {
			Code string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
	}
	if err := pagesGeo.Lookup(net.ParseIP(requestHost(r)), &record); err != nil {
		return ""
	}
	return record.Country.Code
}

type pagesEvent struct {
	Visitor  string `json:"visitor"`
	Session  string `json:"session"`
	Event    string `json:"event"`
	Page     string `json:"page"`
	Screen   string `json:"screen"`
	Referrer string `json:"referrer"`
	Version  string `json:"version"`
	Variant  string `json:"variant"`
	Kind     string `json:"kind"`
}

func (e pagesEvent) valid(model string) bool {
	if !analyticsID.MatchString(e.Visitor) || !analyticsID.MatchString(e.Session) {
		return false
	}
	if e.Screen != "mobile" && e.Screen != "tablet" && e.Screen != "desktop" {
		return false
	}
	if e.Referrer != "" && (len(e.Referrer) > 253 || !pagesHost.MatchString(e.Referrer) || net.ParseIP(e.Referrer) != nil) {
		return false
	}
	switch e.Event {
	case "pageview", "local", "iotcloud", "demos", "community", "qq", "github":
		return e.Version == "" && e.Variant == "" && e.Kind == ""
	case "download":
		if model == "" || !pagesVersion.MatchString(e.Version) {
			return false
		}
		switch e.Variant {
		case "full", "mi-home", "hub", "no-frontend-resources", "fresh-air", "fresh-air-no-frontend-resources":
			return e.Kind == "signed" || e.Kind == "raw" || e.Kind == "full" || e.Kind == "rbl" || e.Kind == "stock_ua"
		case "screen":
			return model == "daikin-g3" && (e.Kind == "firmware" || e.Kind == "bootstrap" || e.Kind == "font" || e.Kind == "migration")
		case "controller":
			return model == "m1" && (e.Kind == "mcu-ota" || e.Kind == "recovery")
		}
	}
	return false
}
func handlePagesEvent(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	if !pagesEnabled() || r.Header.Get("Origin") != pagesOrigin {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// A credential-free simple POST needs no global change to platform CORS.
	w.Header().Set("Access-Control-Allow-Origin", pagesOrigin)
	w.Header().Del("Access-Control-Allow-Credentials")
	if pagesBot.MatchString(r.UserAgent()) || r.Header.Get("DNT") == "1" || r.Header.Get("Sec-GPC") == "1" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !allowAttempt(r, "pages", 120, time.Minute) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	var e pagesEvent
	if decode(r, &e) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	path := pagesPath.FindStringSubmatch(e.Page)
	if path == nil || !e.valid(path[1]) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	browser, os := analyticsAgent(r.UserAgent())
	_, err := app.store.Exec(`INSERT INTO pages_events(ts,visitor,visit,event,page,model,version,variant,kind,referrer,screen,browser,os,country)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, time.Now().Unix(), digest("pages:"+e.Visitor), digest("pages:"+e.Session), e.Event, e.Page, path[1], e.Version, e.Variant, e.Kind, e.Referrer, e.Screen, browser, os, pagesCountry(r))
	if err != nil {
		operationError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func pagesStart(now time.Time, days int) int64 {
	day := now.In(pagesZone)
	return time.Date(day.Year(), day.Month(), day.Day()+1-days, 0, 0, 0, 0, pagesZone).Unix()
}

// Retain daily totals without identifiers once a whole day leaves the 90-day window.
func archivePages(now time.Time) error {
	cutoff := pagesStart(now, 90)
	tx, err := app.store.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO pages_daily(day,views,visitors,downloaders)
 SELECT date(ts,'unixepoch','+8 hours'), SUM(event='pageview'),
 COUNT(DISTINCT CASE WHEN event='pageview' THEN visitor END),COUNT(DISTINCT CASE WHEN event='download' THEN visitor END)
 FROM pages_events WHERE ts<? GROUP BY 1`, cutoff)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM pages_events WHERE ts<?`, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}

type pagesDevice struct {
	Model       string `json:"model"`
	Visitors    int    `json:"visitors"`
	Downloaders int    `json:"downloaders"`
}

func pagesDevices(start int64) ([]pagesDevice, error) {
	rows, err := app.store.Query(`SELECT model,COUNT(*),SUM(downloaded) FROM (
 SELECT model,visitor,MAX(event='download') AS downloaded FROM pages_events
 WHERE ts>=? AND model!='' GROUP BY model,visitor HAVING MAX(event='pageview')=1
 ) GROUP BY model ORDER BY 2 DESC,1`, start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := []pagesDevice{}
	for rows.Next() {
		var row pagesDevice
		if err := rows.Scan(&row.Model, &row.Visitors, &row.Downloaders); err != nil {
			return nil, err
		}
		devices = append(devices, row)
	}
	return devices, rows.Err()
}
func handlePagesAnalytics(w http.ResponseWriter, r *http.Request) {
	if !pagesEnabled() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	days := analyticsDays(w, r)
	if days == 0 {
		return
	}
	now := time.Now().In(pagesZone)
	start := pagesStart(now, days)
	var views, visitors, visits, clicks, downloaders, cloud int
	err := app.store.QueryRow(`SELECT COUNT(*) FILTER(WHERE event='pageview'),COUNT(DISTINCT visitor) FILTER(WHERE event='pageview'),
 COUNT(DISTINCT visit) FILTER(WHERE event='pageview'),COUNT(*) FILTER(WHERE event='download'),
 COUNT(DISTINCT visitor) FILTER(WHERE event='download'),COUNT(DISTINCT visitor) FILTER(WHERE event='iotcloud')
 FROM pages_events WHERE ts>=?`, start).Scan(&views, &visitors, &visits, &clicks, &downloaders, &cloud)
	if err != nil {
		operationError(w, err)
		return
	}
	devices, err := pagesDevices(start)
	if err != nil {
		operationError(w, err)
		return
	}
	result := map[string]any{"days": days, "today": now.Format(time.DateOnly), "visitors": visitors, "pageviews": views, "visits": visits, "clicks": clicks, "downloaders": downloaders, "cloud": cloud, "devices": devices}
	queries := map[string]string{
		"trend":     `SELECT date(ts,'unixepoch','+8 hours'),COUNT(DISTINCT visitor) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 1`,
		"pages":     `SELECT page,COUNT(*) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 2 DESC,1 LIMIT 20`,
		"referrers": `SELECT referrer,COUNT(DISTINCT visit) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 2 DESC,1 LIMIT 20`,
		"countries": `SELECT country,COUNT(DISTINCT visitor) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 2 DESC,1 LIMIT 20`,
		"screens":   `SELECT screen,COUNT(DISTINCT visitor) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 2 DESC`,
		"actions":   `SELECT event,COUNT(DISTINCT visitor) FROM pages_events WHERE ts>=? AND event NOT IN ('pageview','download') GROUP BY 1 ORDER BY 2 DESC`,
		"versions":  `SELECT version,COUNT(*) FROM pages_events WHERE ts>=? AND event='download' AND variant NOT IN ('screen','controller') GROUP BY 1 ORDER BY 2 DESC,1 LIMIT 20`,
		"channels":  `SELECT CASE WHEN instr(version,'-') THEN 'candidate' ELSE 'stable' END,COUNT(*) FROM pages_events WHERE ts>=? AND event='download' AND variant NOT IN ('screen','controller') GROUP BY 1 ORDER BY 2 DESC`,
		"variants":  `SELECT variant,COUNT(*) FROM pages_events WHERE ts>=? AND event='download' GROUP BY 1 ORDER BY 2 DESC`,
		"kinds":     `SELECT kind,COUNT(*) FROM pages_events WHERE ts>=? AND event='download' GROUP BY 1 ORDER BY 2 DESC`,
		"browsers":  `SELECT browser,COUNT(*) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 2 DESC`,
		"systems":   `SELECT os,COUNT(*) FROM pages_events WHERE ts>=? AND event='pageview' GROUP BY 1 ORDER BY 2 DESC`,
	}
	for name, query := range queries {
		rows, err := analyticsRows(query, start)
		if err != nil {
			operationError(w, err)
			return
		}
		result[name] = rows
	}
	jsonResp(w, result)
}
