package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (p *panel) jobs(w http.ResponseWriter, r *http.Request, csrf string) {
	q := r.URL.Query()
	index, _ := strconv.Atoi(q.Get("page"))
	index = min(max(index, 1), 10000)
	page := panelPage{
		Section: "jobs", Title: "构建任务", CSRF: csrf, RequestKey: randomID(), Page: index,
		Project: q.Get("project"), Status: q.Get("status"),
		Projects: p.projectNames(),
		Statuses: []string{queued, waitingCooldown, running, collecting, succeeded, failed, cancelled, noWorker, blockedResource, infraFailed},
	}
	for _, project := range page.Projects {
		var targets []string
		for target := range p.remote.profiles[project].Targets {
			targets = append(targets, target)
		}
		sort.Strings(targets)
		for _, target := range targets {
			page.Choices = append(page.Choices, panelChoice{project + "/" + target, strings.ToUpper(project) + " · " + target})
		}
	}
	if len(page.Projects) != 0 {
		first := page.Projects[0]
		page.Choices = append(page.Choices, panelChoice{first + "/windows", "Windows · 无可用执行机"})
	}
	list, err := p.jobRows(r.Context(), page.Project, page.Status, index, webPageSize)
	if err != nil {
		p.internal(w, err)
		return
	}
	page.More = len(list) > webPageSize
	page.Jobs = list[:min(len(list), webPageSize)]
	p.render(w, 200, page)
}

func (p *panel) failAction(w http.ResponseWriter, csrf string, status int, message string) {
	p.render(w, status, panelPage{Section: "message", Title: "操作未完成", CSRF: csrf, Notice: message})
}

func (p *panel) submit(w http.ResponseWriter, r *http.Request, csrf string) {
	project, target, ok := strings.Cut(r.PostForm.Get("target"), "/")
	if !ok {
		p.failAction(w, csrf, 400, "请选择项目和构建目标")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(25 * time.Second))
	request := submission{Project: project, Target: target, SourceType: "ref",
		Ref: strings.TrimSpace(r.PostForm.Get("ref")), RequestKey: r.PostForm.Get("request_key")}
	result, code, err := p.remote.submitted(r, request, false)
	if err != nil {
		if code != 0 {
			p.failAction(w, csrf, code, err.Error())
		} else if errors.Is(err, errConflict) {
			p.failAction(w, csrf, 409, "提交已经处理，请查看任务列表")
		} else {
			p.internal(w, err)
		}
		return
	}
	p.afterJob(w, r, result)
}

func (p *panel) afterJob(w http.ResponseWriter, r *http.Request, result job) {
	if result.Status == queued {
		wakeScheduler(p.work)
	}
	http.Redirect(w, r, webRoot+"/jobs/"+result.ID, http.StatusSeeOther)
}

func (p *panel) detail(w http.ResponseWriter, r *http.Request, csrf string) {
	id, ok := panelID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	d, err := getDetail(ctx, p.db, id)
	if err != nil {
		p.internal(w, err)
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	offset = max(0, offset)
	page := panelPage{Section: "detail", Title: strings.ToUpper(d.Project) + " · " + d.Target, CSRF: csrf,
		Detail: &d, RequestKey: randomID(), LogOffset: offset}
	page.Artifacts, err = p.remote.artifactList(ctx, id)
	if err != nil {
		p.internal(w, err)
		return
	}
	page.Log, err = p.remote.logPage(ctx, id, offset)
	if err != nil {
		p.internal(w, err)
		return
	}
	p.render(w, 200, page)
}

func panelID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		http.NotFound(w, r)
		return "", false
	}
	return id, true
}

func (p *panel) cancel(w http.ResponseWriter, r *http.Request, _ string) {
	id, ok := panelID(w, r)
	if !ok {
		return
	}
	detail, err := cancelJob(r.Context(), p.db, id)
	if err != nil {
		p.internal(w, err)
		return
	}
	wakeScheduler(p.work)
	p.afterJob(w, r, detail.job)
}

func (p *panel) retry(w http.ResponseWriter, r *http.Request, csrf string) {
	id, ok := panelID(w, r)
	if !ok {
		return
	}
	d, err := getDetail(r.Context(), p.db, id)
	if err != nil {
		p.internal(w, err)
		return
	}
	_, hasProfile := p.remote.profiles[d.Project].Targets[d.Target]
	if !d.buildsSource() || !hasProfile || p.remote.box == nil ||
		(d.Status != failed && d.Status != cancelled && d.Status != infraFailed && d.Status != blockedResource) {
		p.failAction(w, csrf, 409, "该任务当前不可重试")
		return
	}
	request := d.submission
	request.RequestKey = r.PostForm.Get("request_key")
	if _, err := request.validate(); err != nil {
		p.failAction(w, csrf, 400, err.Error())
		return
	}
	if request.SourceType == "dirty" {
		if _, err := os.Stat(filepath.Join(p.remote.stateDir, "inputs", request.DirtyHash+".tar.gz")); err != nil {
			p.failAction(w, csrf, 410, "快照已过期，请重新从开发机提交")
			return
		}
	}
	j, err := saveSubmission(r.Context(), p.db, request, queued)
	if err != nil {
		p.internal(w, err)
		return
	}
	p.afterJob(w, r, j)
}

func (p *panel) download(w http.ResponseWriter, r *http.Request, _ string) {
	id, ok := panelID(w, r)
	name := r.PathValue("name")
	if !ok {
		return
	}
	if !artifactName.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	// The shared handler enforces Azure location, retention and the egress budget.
	copy := r.Clone(r.Context())
	copy.URL.Path = "/v1/jobs/" + id + "/artifacts/" + name
	copy.URL.RawPath = ""
	copy.RequestURI = copy.URL.RequestURI()
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	p.api.ServeHTTP(w, copy)
}

func (p *panel) retrieve(w http.ResponseWriter, r *http.Request, csrf string) {
	id, ok := panelID(w, r)
	name := r.PathValue("name")
	if !ok {
		return
	}
	if !artifactName.MatchString(name) || r.PostForm.Get("confirm") != "wake" {
		p.failAction(w, csrf, 400, "请确认唤醒执行机")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(7 * time.Minute))
	if err := p.remote.retrieveArtifact(r.Context(), id, name); err != nil {
		if errors.Is(err, errNotFound) {
			p.internal(w, err)
		} else {
			p.failAction(w, csrf, 409, "暂时无法回传，请在任务队列空闲、执行机冷却结束后重试")
		}
		return
	}
	http.Redirect(w, r, webRoot+"/jobs/"+id, http.StatusSeeOther)
}

func (p *panel) projects(w http.ResponseWriter, r *http.Request, csrf string) {
	project := r.URL.Query().Get("project")
	page := panelPage{Section: "projects", Title: "项目归档", CSRF: csrf, Projects: p.projectNames(), Project: project}
	for _, name := range page.Projects {
		var targets []string
		for target := range p.remote.profiles[name].Targets {
			targets = append(targets, target)
		}
		sort.Strings(targets)
		page.Choices = append(page.Choices, panelChoice{strings.ToUpper(name), strings.Join(targets, " · ")})
	}
	rows, err := p.db.QueryContext(r.Context(), `SELECT jobs.id,jobs.project,jobs.target,jobs.commit_sha,
		jobs.source_type,artifacts.rel_path,artifacts.sha256,artifacts.size,artifacts.location
		FROM artifacts JOIN jobs ON jobs.id=artifacts.job_id WHERE jobs.status='SUCCEEDED'
		AND (?='' OR jobs.project=?) AND (pinned=1 OR expires_at IS NULL OR expires_at>?)
		ORDER BY jobs.updated_at DESC LIMIT 100`, project, project, time.Now().UnixMilli())
	if err != nil {
		p.internal(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var artifact panelArtifact
		err := rows.Scan(&artifact.JobID, &artifact.Project, &artifact.Target, &artifact.Version, &artifact.Source,
			&artifact.Path, &artifact.SHA, &artifact.Size, &artifact.Location)
		if err != nil {
			p.internal(w, err)
			return
		}
		page.Archived = append(page.Archived, artifact)
	}
	if err := rows.Err(); err != nil {
		p.internal(w, err)
		return
	}
	p.render(w, 200, page)
}
