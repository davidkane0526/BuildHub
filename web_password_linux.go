package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const passwordPrefix = "$argon2id$v=19$m=19456,t=2,p=1$"
const minPassword = 15
const maxPassword = 128
const setupLifetime = 15 * time.Minute

type passwordRecord struct {
	encoded string
	salt    []byte
	hash    []byte
}

func loadPassword(path string) (*passwordRecord, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 256 {
		return nil, errors.New("unsafe BuildHub Web password record")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	encoded := strings.TrimSuffix(string(data), "\n")
	rest, ok := strings.CutPrefix(encoded, passwordPrefix)
	saltText, hashText, split := strings.Cut(rest, "$")
	salt, saltErr := base64.RawStdEncoding.DecodeString(saltText)
	hash, hashErr := base64.RawStdEncoding.DecodeString(hashText)
	if !ok || !split || saltErr != nil || hashErr != nil || len(salt) != 16 || len(hash) != 32 {
		return nil, errors.New("invalid BuildHub Web password record")
	}
	return &passwordRecord{encoded: encoded, salt: salt, hash: hash}, nil
}

func passwordKey(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32)
}

func (record *passwordRecord) matches(password string) bool {
	return len(password) > 0 && len(password) <= 4*maxPassword &&
		subtle.ConstantTimeCompare(passwordKey(password, record.salt), record.hash) == 1
}

func (p *panel) savePassword(password, confirm string) error {
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) < minPassword ||
		utf8.RuneCountInString(password) > maxPassword || strings.TrimSpace(password) == "" {
		return errors.New("请使用 15 至 128 个字符的密码")
	}
	if password != confirm {
		return errors.New("两次输入的密码不一致")
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	hash := passwordKey(password, salt)
	base64Text := base64.RawStdEncoding.EncodeToString
	record := &passwordRecord{encoded: passwordPrefix + base64Text(salt) + "$" + base64Text(hash), salt: salt, hash: hash}
	file, err := os.CreateTemp(filepath.Dir(p.passwordPath), ".web-password-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(record.encoded + "\n")
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), p.passwordPath); err != nil {
		return err
	}
	p.password.Store(record)
	return nil
}

func (p *panel) sessionDigest(value string) string {
	if record := p.password.Load(); record != nil {
		value += "\x00" + record.encoded
	}
	return p.digest("session", value)
}

func (p *panel) issueSession(w http.ResponseWriter, r *http.Request) {
	value := strconv.FormatInt(time.Now().Add(8*time.Hour).Unix(), 10) + "-" + randomID()
	p.cookie(w, r, value+"."+p.sessionDigest(value), 8)
}

func (p *panel) beginAuth(w http.ResponseWriter) bool {
	select {
	case p.authSlot <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "请稍后重试", http.StatusTooManyRequests)
		return false
	}
	if time.Since(p.authWindow) >= time.Minute {
		p.authWindow = time.Now()
		p.authFailures = 0
	}
	if p.authFailures >= 6 {
		<-p.authSlot
		w.Header().Set("Retry-After", "60")
		http.Error(w, "尝试次数过多，请稍后重试", http.StatusTooManyRequests)
		return false
	}
	return true
}

func (p *panel) login(w http.ResponseWriter, r *http.Request) {
	if !p.beginAuth(w) {
		return
	}
	defer func() { <-p.authSlot }()
	record := p.password.Load()
	if record == nil {
		http.Redirect(w, r, webRoot+"/setup", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	if r.ParseForm() != nil || !record.matches(r.PostForm.Get("password")) {
		p.authFailures++
		p.render(w, 401, panelPage{Section: "login", Title: "登录 BuildHub", Notice: "密码不正确"})
		return
	}
	p.authFailures = 0
	p.issueSession(w, r)
	http.Redirect(w, r, webRoot+"/", http.StatusSeeOther)
}

func (p *panel) setupView(w http.ResponseWriter, r *http.Request) {
	if p.password.Load() != nil {
		http.Redirect(w, r, webRoot+"/login", http.StatusSeeOther)
		return
	}
	p.render(w, 200, p.setupPage(r))
}

func (p *panel) setupPage(r *http.Request) panelPage {
	page := panelPage{Section: "setup", Title: "设置 BuildHub 密码"}
	if session := p.session(r); session != "" {
		page.CSRF = p.digest("form", session)
	}
	return page
}

func (p *panel) validSetupGrant(raw string) bool {
	value, signature, valid := strings.Cut(raw, ".")
	expiry, nonce, found := strings.Cut(value, "-")
	timestamp, err := strconv.ParseInt(expiry, 10, 64)
	now := time.Now()
	return valid && found && err == nil && idPattern.MatchString(nonce) && timestamp > now.Unix() &&
		timestamp <= now.Add(setupLifetime).Unix() && hmac.Equal([]byte(signature), []byte(p.digest("setup", value)))
}

func (p *panel) setupPassword(w http.ResponseWriter, r *http.Request) {
	if !p.beginAuth(w) {
		return
	}
	defer func() { <-p.authSlot }()
	if p.password.Load() != nil {
		http.Redirect(w, r, webRoot+"/login", http.StatusSeeOther)
		return
	}
	page := p.setupPage(r)
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if r.ParseForm() != nil {
		http.Error(w, "表单无效", http.StatusBadRequest)
		return
	}
	signedIn := page.CSRF != "" && hmac.Equal([]byte(page.CSRF), []byte(r.PostForm.Get("csrf")))
	token := strings.TrimSpace(r.PostForm.Get("token"))
	grant := r.PostForm.Get("grant")
	if p.validSetupGrant(grant) {
		page.SetupGrant = grant
	}
	if !signedIn && page.SetupGrant == "" && subtle.ConstantTimeCompare([]byte(token), []byte(p.token)) != 1 {
		p.authFailures++
		page.Notice = "设置链接已失效或访问令牌不正确"
		p.render(w, 401, page)
		return
	}
	if err := p.savePassword(r.PostForm.Get("password"), r.PostForm.Get("confirm")); err != nil {
		p.passwordError(w, page, err)
		return
	}
	p.authFailures = 0
	p.issueSession(w, r)
	http.Redirect(w, r, webRoot+"/", http.StatusSeeOther)
}

func (p *panel) passwordView(w http.ResponseWriter, r *http.Request, csrf string) {
	if p.password.Load() == nil {
		http.Redirect(w, r, webRoot+"/setup", http.StatusSeeOther)
		return
	}
	page := panelPage{Section: "password", Title: "修改密码", CSRF: csrf}
	if r.URL.Query().Get("changed") == "1" {
		page.Notice = "密码已更新"
	}
	p.render(w, 200, page)
}

func (p *panel) changePassword(w http.ResponseWriter, r *http.Request, csrf string) {
	if !p.beginAuth(w) {
		return
	}
	defer func() { <-p.authSlot }()
	record := p.password.Load()
	if record == nil {
		http.Redirect(w, r, webRoot+"/setup", http.StatusSeeOther)
		return
	}
	page := panelPage{Section: "password", Title: "修改密码", CSRF: csrf}
	if !record.matches(r.PostForm.Get("current")) {
		p.authFailures++
		page.Notice = "当前密码不正确"
		p.render(w, 401, page)
		return
	}
	if err := p.savePassword(r.PostForm.Get("password"), r.PostForm.Get("confirm")); err != nil {
		p.passwordError(w, page, err)
		return
	}
	p.authFailures = 0
	p.issueSession(w, r)
	http.Redirect(w, r, webRoot+"/password?changed=1", http.StatusSeeOther)
}

func (p *panel) passwordError(w http.ResponseWriter, page panelPage, err error) {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		p.internal(w, err)
		return
	}
	page.Notice = err.Error()
	p.render(w, http.StatusBadRequest, page)
}
