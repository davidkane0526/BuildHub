package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const webRoot = "/buildhub"
const webCookie = "buildhub_session"
const webPageSize = 30

//go:embed web/*.html web/*.css web/*.js
var webFiles embed.FS

type panel struct {
	db           *sql.DB
	remote       *remoteScheduler
	work         chan<- struct{}
	api          http.Handler
	origin       string
	token        string
	templates    *template.Template
	password     atomic.Pointer[passwordRecord]
	passwordPath string
	authSlot     chan struct{}
	authFailures int
	authWindow   time.Time
}

type panelPage struct {
	SetupGrant                                        string
	Section, Title, Notice, BackURL, CSRF, RequestKey string
	Projects, Statuses                                []string
	Choices                                           []panelChoice
	Project, Status                                   string
	Metrics                                           []panelMetric
	Jobs                                              []job
	Active                                            *job
	Detail                                            *jobDetail
	Artifacts                                         []storedArtifact
	Archived                                          []panelArtifact
	Log                                               logPage
	LogOffset                                         int64
	Page                                              int
	Workers                                           int
	More                                              bool
}

type panelChoice struct{ Value, Label string }
type panelMetric struct {
	Label, Value, Note string
	Percent            int
	HasMeter           bool
}
type panelArtifact struct {
	JobID, Project, Target, Version, Source string
	storedArtifact
}

func startPanel(db *sql.DB, remote *remoteScheduler, work chan<- struct{}, shared http.Handler) (*http.Server, net.Listener, error) {
	origin := os.Getenv("BUILDHUB_WEB_ORIGIN")
	if origin == "" {
		return nil, nil, nil
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, nil, errors.New("invalid BuildHub Web origin")
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "web.token"))
	if err != nil {
		return nil, nil, err
	}
	token := strings.TrimSpace(string(raw))
	if !hash256.MatchString(token) {
		return nil, nil, errors.New("invalid BuildHub Web token")
	}
	p, err := newPanel(db, remote, work, shared, origin, token)
	if err != nil {
		return nil, nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:18781")
	if err != nil {
		return nil, nil, err
	}
	server := &http.Server{
		Handler: p.routes(), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 8 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	return server, listener, nil
}

func newPanel(db *sql.DB, remote *remoteScheduler, work chan<- struct{}, shared http.Handler, origin, token string) (*panel, error) {
	funcs := template.FuncMap{
		"status": panelStatus, "stamp": panelTime, "size": panelSize,
		"short": func(value string) string {
			return value[:min(10, len(value))]
		},
		"previous": func(page int) int { return max(1, page-1) },
		"next":     func(page int) int { return page + 1 },
		"retryable": func(j *jobDetail) bool {
			return j.buildsSource() && (j.Status == failed || j.Status == cancelled || j.Status == infraFailed || j.Status == blockedResource)
		},
		"cancellable": func(j *jobDetail) bool {
			_, final := statusExit(j.Status)
			return !final && !j.CancelRequested
		},
	}
	templates, err := template.New("panel").Funcs(funcs).ParseFS(webFiles, "web/*.html")
	if err != nil {
		return nil, err
	}
	p := &panel{db: db, remote: remote, work: work, api: shared, origin: origin, token: token, templates: templates,
		passwordPath: filepath.Join(remote.stateDir, "web.password"), authSlot: make(chan struct{}, 1)}
	record, err := loadPassword(p.passwordPath)
	if err != nil {
		return nil, err
	}
	p.password.Store(record)
	return p, nil
}

func (p *panel) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, webRoot+"/", http.StatusSeeOther)
	})
	mux.HandleFunc("GET "+webRoot+"/assets/panel.css", func(w http.ResponseWriter, r *http.Request) {
		css, _ := webFiles.ReadFile("web/panel.css")
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(css)
	})
	mux.HandleFunc("GET "+webRoot+"/{$}", p.require(p.overview))
	mux.HandleFunc("GET "+webRoot+"/assets/setup.js", func(w http.ResponseWriter, r *http.Request) {
		script, _ := webFiles.ReadFile("web/setup.js")
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(script)
	})
	mux.HandleFunc("GET "+webRoot+"/login", p.loginView)
	mux.HandleFunc("POST "+webRoot+"/login", p.login)
	mux.HandleFunc("GET "+webRoot+"/setup", p.setupView)
	mux.HandleFunc("POST "+webRoot+"/setup", p.setupPassword)
	mux.HandleFunc("GET "+webRoot+"/password", p.require(p.passwordView))
	mux.HandleFunc("POST "+webRoot+"/password", p.require(p.changePassword))
	mux.HandleFunc("POST "+webRoot+"/logout", p.require(p.logout))
	mux.HandleFunc("GET "+webRoot+"/jobs", p.require(p.jobs))
	mux.HandleFunc("POST "+webRoot+"/jobs", p.require(p.submit))
	mux.HandleFunc("GET "+webRoot+"/jobs/{id}", p.require(p.detail))
	mux.HandleFunc("POST "+webRoot+"/jobs/{id}/cancel", p.require(p.cancel))
	mux.HandleFunc("POST "+webRoot+"/jobs/{id}/retry", p.require(p.retry))
	mux.HandleFunc("GET "+webRoot+"/jobs/{id}/artifacts/{name}", p.require(p.download))
	mux.HandleFunc("POST "+webRoot+"/jobs/{id}/artifacts/{name}/retrieve", p.require(p.retrieve))
	mux.HandleFunc("GET "+webRoot+"/projects", p.require(p.projects))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		headers.Set("Cache-Control", "no-store")
		headers.Set("X-Content-Type-Options", "nosniff")
		// Keep the Origin header on same-origin browser form submissions.
		headers.Set("Referrer-Policy", "same-origin")
		headers.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		if p.requestOrigin(r) == "" {
			http.Error(w, "访问地址无效", http.StatusMisdirectedRequest)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Origin") != p.requestOrigin(r) {
			http.Error(w, "请求来源无效", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (p *panel) requestOrigin(r *http.Request) string {
	if "https://"+strings.ToLower(r.Host) == p.origin {
		return p.origin
	}
	switch r.Host {
	case "127.0.0.1:18781", "localhost:18781":
		return "http://" + r.Host
	default:
		return ""
	}
}

func (p *panel) digest(purpose, value string) string {
	mac := hmac.New(sha256.New, []byte(p.token))
	_, _ = io.WriteString(mac, purpose+"\x00"+value)
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *panel) session(r *http.Request) string {
	cookie, err := r.Cookie(webCookie)
	if err != nil || len(cookie.Value) > 128 {
		return ""
	}
	value, signature, valid := strings.Cut(cookie.Value, ".")
	expiry, _, found := strings.Cut(value, "-")
	timestamp, err := strconv.ParseInt(expiry, 10, 64)
	if !valid || !found || err != nil || timestamp <= time.Now().Unix() ||
		!hmac.Equal([]byte(signature), []byte(p.sessionDigest(value))) {
		return ""
	}
	return value
}

func (p *panel) cookie(w http.ResponseWriter, r *http.Request, value string, hours int) {
	seconds := hours * 3600
	http.SetCookie(w, &http.Cookie{Name: webCookie, Value: value, Path: webRoot + "/",
		MaxAge: seconds, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: p.requestOrigin(r) == p.origin})
}

func (p *panel) require(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := p.session(r)
		if session == "" {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, webRoot+"/login", http.StatusSeeOther)
			} else {
				http.Error(w, "需要登录 BuildHub", http.StatusUnauthorized)
			}
			return
		}
		csrf := p.digest("form", session)
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 8192)
			if r.ParseForm() != nil || !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(csrf)) {
				http.Error(w, "表单已失效", http.StatusForbidden)
				return
			}
		}
		next(w, r, csrf)
	}
}

func (p *panel) render(w http.ResponseWriter, code int, page panelPage) {
	page.BackURL = p.origin + "/"
	var body bytes.Buffer
	if err := p.templates.ExecuteTemplate(&body, "page", page); err != nil {
		p.internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = body.WriteTo(w)
}

func (p *panel) loginView(w http.ResponseWriter, r *http.Request) {
	if p.password.Load() == nil {
		http.Redirect(w, r, webRoot+"/setup", http.StatusSeeOther)
		return
	}
	if p.session(r) != "" {
		http.Redirect(w, r, webRoot+"/", http.StatusSeeOther)
		return
	}
	p.render(w, 200, panelPage{Section: "login", Title: "登录 BuildHub"})
}

func (p *panel) logout(w http.ResponseWriter, r *http.Request, _ string) {
	p.cookie(w, r, "", -1)
	http.Redirect(w, r, webRoot+"/login", http.StatusSeeOther)
}

func (p *panel) internal(w http.ResponseWriter, err error) {
	if errors.Is(err, errNotFound) {
		http.Error(w, "任务或产物不存在", http.StatusNotFound)
		return
	}
	log.Printf("BuildHub panel: %v", err)
	http.Error(w, "暂时无法读取 BuildHub 数据", http.StatusInternalServerError)
}

func panelStatus(status string) string {
	switch status {
	case queued:
		return "排队中"
	case waitingCooldown:
		return "等待冷却"
	case running:
		return "运行中"
	case collecting:
		return "回传中"
	case succeeded:
		return "已通过"
	case failed:
		return "构建失败"
	case cancelled:
		return "已取消"
	case noWorker:
		return "无可用执行机"
	case blockedResource:
		return "资源不足"
	case infraFailed:
		return "基础设施异常"
	case starting, dispatching:
		return "启动中"
	default:
		return status
	}
}

func panelSize(size int64) string {
	if size >= 1<<30 {
		return fmt.Sprintf("%.2f GiB", float64(size)/(1<<30))
	}
	if size >= 1<<20 {
		return fmt.Sprintf("%.2f MiB", float64(size)/(1<<20))
	}
	if size >= 1<<10 {
		return fmt.Sprintf("%.1f KiB", float64(size)/(1<<10))
	}
	return fmt.Sprintf("%d B", size)
}

func panelTime(ms int64) string {
	return time.UnixMilli(ms).In(time.FixedZone("SGT", 8*60*60)).Format("01-02 15:04:05")
}

func (p *panel) projectNames() []string {
	names := make([]string, 0, len(p.remote.profiles))
	for name := range p.remote.profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (p *panel) overview(w http.ResponseWriter, r *http.Request, csrf string) {
	page := panelPage{Section: "overview", Title: "构建总览", CSRF: csrf, Workers: p.remote.workerCount()}
	ctx := r.Context()
	var azure, box int64
	err := p.db.QueryRowContext(ctx, "SELECT azure_egress_bytes,instabox_egress_bytes FROM usage_monthly WHERE month=?",
		time.Now().UTC().Format("2006-01")).Scan(&azure, &box)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		p.internal(w, err)
		return
	}
	var disk unix.Statfs_t
	if unix.Statfs(p.remote.stateDir, &disk) == nil {
		available, total := int64(disk.Bavail)*int64(disk.Bsize), int64(disk.Blocks)*int64(disk.Bsize)
		if total > 0 {
			page.Metrics = append(page.Metrics, panelMetric{"Azure 磁盘可用", panelSize(available), "总容量 " + panelSize(total), int(100 * (total - available) / total), true})
		}
	}
	page.Metrics = append(page.Metrics,
		panelMetric{"Azure 出站", panelSize(azure), "本月 " + panelSize(monthlyTransferBudget) + " 配额", int(100 * azure / monthlyTransferBudget), true},
		panelMetric{"InstaBox 出站", panelSize(box), "本月 " + panelSize(monthlyTransferBudget) + " 配额", int(100 * box / monthlyTransferBudget), true})
	active, err := scanJob(p.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE status IN ('RUNNING','COLLECTING','WAITING_COOLDOWN') ORDER BY updated_at DESC LIMIT 1"))
	if err == nil {
		page.Active = &active
	} else if !errors.Is(err, sql.ErrNoRows) {
		p.internal(w, err)
		return
	}
	page.Jobs, err = p.jobRows(ctx, "", "", 1, 6)
	if err != nil {
		p.internal(w, err)
		return
	}
	page.Jobs = page.Jobs[:min(6, len(page.Jobs))]
	p.render(w, 200, page)
}

func (p *panel) jobRows(ctx context.Context, project, status string, page, size int) ([]job, error) {
	rows, err := p.db.QueryContext(ctx, "SELECT "+jobColumns+` FROM jobs
		WHERE (?='' OR project=?) AND (?='' OR status=?) ORDER BY created_at DESC, rowid DESC LIMIT ? OFFSET ?`,
		project, project, status, status, size+1, (page-1)*size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []job
	for rows.Next() {
		item, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
