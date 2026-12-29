package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type TaskState string

const (
	TaskQueued              TaskState = "queued"
	TaskRunning             TaskState = "running"
	TaskWaitingVerification TaskState = "waiting_verification"
	TaskPaused              TaskState = "paused"
	TaskDone                TaskState = "done"
	TaskError               TaskState = "error"
)

type Task struct {
	ID            int       `json:"id"`
	URL           string    `json:"url"`
	Title         string    `json:"title"`
	DownloadRoot  string    `json:"downloadRoot"`
	OutputDir     string    `json:"outputDir"`
	Headless      bool      `json:"headless"`
	HttpOnly      bool      `json:"httpOnly"`
	ThumbnailPath string    `json:"thumbnailPath"`
	Worker        string    `json:"worker"`
	WorkerSource  string    `json:"workerSource"`
	State         TaskState `json:"state"`
	Detail        string    `json:"detail"`
	SpeedText     string    `json:"speedText,omitempty"`
	Percent       float64   `json:"percent"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type AppState struct {
	Tasks       []*Task       `json:"tasks"`
	Queue       int           `json:"queueLen"`
	Concurrency int           `json:"concurrency"`
	Counts      Counts        `json:"counts"`
	Logs        []string      `json:"logs"`
	Adblock     AdblockStatus `json:"adblock"`
	NextID      int           `json:"nextId"`
}

type Counts struct {
	Queued  int `json:"queued"`
	Running int `json:"running"`
	Paused  int `json:"paused"`
	Done    int `json:"done"`
	Error   int `json:"error"`
}

type ImportHistoryResult struct {
	Imported int
	Skipped  int
	Errors   int
	ErrorIDs []int
}

type AdblockStatus struct {
	Source       string `json:"source"`
	URL          string `json:"url"`
	Date         string `json:"date"`
	UpdatedAt    string `json:"updatedAt"`
	PatternCount int    `json:"patternCount"`
	IgnoredCount int    `json:"ignoredCount"`
	CacheExists  bool   `json:"cacheExists"`
	CacheMTime   string `json:"cacheMtime"`
	CacheFile    string `json:"cacheFile"`
	Ready        bool   `json:"ready"`
}

type LogBuffer struct {
	mu      sync.Mutex
	max     int
	lines   []string
	partial string
}

type refreshHookFunc func()

func NewLogBuffer(max int) *LogBuffer {
	if max <= 0 {
		max = 200
	}
	return &LogBuffer{max: max}
}

var appLogs = NewLogBuffer(300)
var appLogFile *os.File
var appRefreshHook atomic.Pointer[refreshHookFunc]
var bootstrapTraceMu sync.Mutex

func setAppRefreshHook(fn func()) {
	if fn == nil {
		appRefreshHook.Store(nil)
		return
	}
	hook := refreshHookFunc(fn)
	appRefreshHook.Store(&hook)
}

func signalAppRefresh() {
	hook := appRefreshHook.Load()
	if hook == nil || *hook == nil {
		return
	}
	(*hook)()
}

func bootstrapTrace(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	path := filepath.Join(projectRootDir(), ".tmp", "bootstrap.log")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	bootstrapTraceMu.Lock()
	defer bootstrapTraceMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, time.Now().Format("2006/01/02 15:04:05.000"), msg)
}

func (b *LogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	changed := false
	b.partial += string(p)
	for {
		idx := strings.IndexByte(b.partial, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(b.partial[:idx], "\r")
		if line != "" {
			b.lines = append(b.lines, line)
			if len(b.lines) > b.max {
				b.lines = b.lines[len(b.lines)-b.max:]
			}
			changed = true
		}
		b.partial = b.partial[idx+1:]
	}
	b.mu.Unlock()
	if changed {
		signalAppRefresh()
	}
	return len(p), nil
}

func (b *LogBuffer) Snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	result := make([]string, 0, len(b.lines)+1)
	result = append(result, b.lines...)
	if tail := strings.TrimSpace(b.partial); tail != "" {
		result = append(result, tail)
	}
	return result
}

type Manager struct {
	mu                sync.Mutex
	quitOnce          sync.Once
	closeWorkersOnce  sync.Once
	workerActions     sync.WaitGroup // Add under mu, only before stopping.
	taskRuns          sync.WaitGroup // Scheduler registers each run under mu.
	nextID            int
	concurrency       int
	running           int
	runningIDs        map[int]bool
	profileCleanupIDs map[int]int // count of outstanding action-owned cleanups
	stopping          bool
	tasks             map[int]*Task
	order             []int
	pending           []int // registered under mu; wake is only a scheduler notification
	activeWorkers     map[int]activeTaskWorker
	stopped           chan struct{}
	wake              chan struct{}
}

func NewManager() *Manager {
	m := &Manager{
		nextID:            1,
		concurrency:       1,
		tasks:             make(map[int]*Task),
		pending:           make([]int, 0, 32),
		activeWorkers:     make(map[int]activeTaskWorker),
		runningIDs:        make(map[int]bool),
		profileCleanupIDs: make(map[int]int),
		stopped:           make(chan struct{}),
		wake:              make(chan struct{}, 1),
	}
	return m
}

type activeTaskWorker interface {
	Close()
}

func (m *Manager) Start() {
	go m.workerLoop()
}

func (m *Manager) RestoreFromPersistedState(state *persistedAppState) {
	if state == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.tasks = make(map[int]*Task)
	m.order = m.order[:0]
	maxID := 0
	for _, task := range state.Tasks {
		if task == nil {
			continue
		}
		copyTask := *task
		copyTask.URL = strings.TrimSpace(copyTask.URL)
		copyTask.Title = strings.TrimSpace(copyTask.Title)
		copyTask.DownloadRoot = strings.TrimSpace(copyTask.DownloadRoot)
		copyTask.Detail = strings.TrimSpace(copyTask.Detail)
		copyTask.SpeedText = strings.TrimSpace(copyTask.SpeedText)
		switch copyTask.State {
		case TaskQueued, TaskRunning, TaskWaitingVerification:
			copyTask.State = TaskPaused
			copyTask.SpeedText = ""
			if copyTask.Detail == "" || strings.EqualFold(copyTask.Detail, "queued") || strings.EqualFold(copyTask.Detail, "starting task") {
				copyTask.Detail = "restored after restart"
			}
		case TaskPaused:
			copyTask.SpeedText = ""
		case TaskDone, TaskError:
			// Known inactive states already survive a restart as-is.
		default:
			// Preserve a recoverable task from older or edited histories but
			// do not start work based on an unrecognized state.
			log.Printf("task history restored paused id=%d unknown state=%q", copyTask.ID, copyTask.State)
			copyTask.State = TaskPaused
			copyTask.SpeedText = ""
			if copyTask.Detail == "" {
				copyTask.Detail = "restored after restart (unrecognized state)"
			}
		}
		if copyTask.CreatedAt.IsZero() {
			copyTask.CreatedAt = time.Now()
		}
		if copyTask.UpdatedAt.IsZero() {
			copyTask.UpdatedAt = copyTask.CreatedAt
		}
		copyTask.Headless = defaultHeadlessForTask(copyTask.URL, copyTask.Worker)
		m.tasks[copyTask.ID] = &copyTask
		m.order = append(m.order, copyTask.ID)
		if copyTask.ID > maxID {
			maxID = copyTask.ID
		}
	}

	nextID := state.NextTaskID
	if nextID <= maxID {
		nextID = maxID + 1
	}
	m.nextID = nextFreeTaskID(nextID, func(id int) bool { return m.tasks[id] != nil })
	if state.Concurrency > 0 {
		m.concurrency = clampConcurrency(state.Concurrency)
	}
}

func nextFreeTaskID(start int, used func(int) bool) int {
	for {
		if start <= 0 || start >= math.MaxInt {
			start = 1
		}
		if !used(start) {
			return start
		}
		start++
	}
}

// Cleanup and progress callbacks still address an old task by ID after its
// row has been removed from the library.
func (m *Manager) taskIDReservedLocked(id int) bool {
	_, present := m.tasks[id]
	return present || m.runningIDs[id] || m.profileCleanupIDs[id] > 0
}

func (m *Manager) AddTask(url, title, downloadRoot string, headless bool, httpOnly bool) *Task {
	m.mu.Lock()
	inUse := m.taskIDReservedLocked
	id := nextFreeTaskID(m.nextID, inUse)
	now := time.Now()
	worker := ""
	route := prefilterSiteRoute(url)
	if route.ok {
		worker = route.adapter.name
	}
	task := &Task{
		ID:           id,
		URL:          strings.TrimSpace(url),
		Title:        strings.TrimSpace(title),
		DownloadRoot: strings.TrimSpace(downloadRoot),
		Headless:     headless,
		HttpOnly:     httpOnly,
		Worker:       worker,
		WorkerSource: route.source,
		State:        TaskQueued,
		Detail:       "queued",
		SpeedText:    "",
		Percent:      0,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	m.tasks[id] = task
	m.nextID = nextFreeTaskID(id+1, inUse)
	m.order = append([]int{id}, m.order...)
	m.pending = append(m.pending, id)
	added := *task
	m.mu.Unlock()

	if added.Worker != "" {
		log.Printf("task queued id=%d url=%s worker=%s route=%s downloadRoot=%s headless=%v httpOnly=%v", id, added.URL, added.Worker, route.source, added.DownloadRoot, added.Headless, added.HttpOnly)
	} else {
		log.Printf("task queued id=%d url=%s worker=auto route=%s downloadRoot=%s headless=%v httpOnly=%v", id, added.URL, route.source, added.DownloadRoot, added.Headless, added.HttpOnly)
	}
	signalAppRefresh()
	m.signalScheduler()
	return &added
}

func defaultHeadlessForTask(rawURL, worker string) bool {
	route := resolveSiteRoute(rawURL, worker)
	return defaultHeadlessForRoute(route, rawURL)
}

func defaultHeadlessForRoute(route siteRoute, rawURL string) bool {
	switch route.adapter.name {
	case "myreadingmanga":
		return true
	default:
		_ = rawURL
		return true
	}
}

// Parse the address the same way for routing, duplicate detection and browser
// navigation. Only a leading scheme counts, not one inside a query parameter.
func parseTaskWebURL(raw string) (*url.URL, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, errors.New("empty task URL")
	}
	inferredScheme := false
	switch {
	case strings.HasPrefix(text, "//"):
		text = "https:" + text
		inferredScheme = true
	case strings.HasPrefix(text, "/"):
		return nil, errors.New("task URL must include a host")
	default:
		schemeEnd := strings.Index(text, "://")
		firstSep := strings.IndexAny(text, "/?#")
		if schemeEnd < 0 || (firstSep >= 0 && firstSep < schemeEnd) {
			text = "https://" + text
			inferredScheme = true
		}
	}
	parsed, err := url.Parse(text)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("task URL must be an HTTP or HTTPS address")
	}
	// Without an explicit web scheme, an authority with userinfo is
	// ambiguous (for example an email address or a mailto link).
	if inferredScheme && parsed.User != nil {
		return nil, errors.New("task URL without HTTP or HTTPS scheme must not include user information")
	}
	return parsed, nil
}

func canonicalTaskURL(raw string) string {
	parsed, err := parseTaskWebURL(raw)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Fragment, parsed.RawFragment = "", ""
	switch escaped := parsed.EscapedPath(); {
	case escaped == "" || escaped == "/":
		parsed.Path, parsed.RawPath = "/", ""
	case strings.HasSuffix(escaped, "/"):
		// Trim a literal separator only; a final %2F is part of the
		// escaped address and can identify a different resource.
		parsed.Path = strings.TrimSuffix(parsed.Path, "/")
		parsed.RawPath = strings.TrimSuffix(parsed.RawPath, "/")
	}
	return parsed.String()
}

func (m *Manager) FindTaskByURL(rawURL string) *Task {
	key := canonicalTaskURL(rawURL)
	if key == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.order) - 1; i >= 0; i-- {
		id := m.order[i]
		task, ok := m.tasks[id]
		if !ok || task == nil {
			continue
		}
		if canonicalTaskURL(task.URL) == key {
			copyTask := *task
			return &copyTask
		}
	}
	return nil
}

func taskWorkerTitle(task Task) string {
	title := strings.TrimSpace(task.Title)
	if title == "" || title == "pending" {
		return ""
	}
	if strings.EqualFold(title, strings.TrimSpace(task.URL)) {
		return ""
	}
	lowered := strings.ToLower(title)
	if strings.HasPrefix(lowered, "http://") || strings.HasPrefix(lowered, "https://") {
		return ""
	}
	return title
}

func resultString(result map[string]any, key string) string {
	if len(result) == 0 {
		return ""
	}
	raw, ok := result[key]
	if !ok || raw == nil {
		return ""
	}
	text := strings.TrimSpace(fmt.Sprint(raw))
	if text == "" || strings.EqualFold(text, "<nil>") {
		return ""
	}
	return text
}

func titleFromOutputDir(outputDir string) string {
	outputDir = strings.TrimSpace(outputDir)
	if outputDir == "" {
		return ""
	}
	base := strings.TrimSpace(filepath.Base(filepath.Clean(outputDir)))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	return base
}

func (m *Manager) ClearCompleted() {
	m.mu.Lock()
	defer m.mu.Unlock()

	nextTasks := make(map[int]*Task)
	var nextOrder []int
	for _, id := range m.order {
		task, ok := m.tasks[id]
		if !ok {
			continue
		}
		if task.State == TaskDone {
			continue
		}
		nextTasks[id] = task
		nextOrder = append(nextOrder, id)
	}
	m.tasks = nextTasks
	m.order = nextOrder
	log.Printf("clear completed tasks remaining=%d", len(nextOrder))
	signalAppRefresh()
}

func (m *Manager) ImportHistoryTasks(tasks []*Task) ImportHistoryResult {
	var result ImportHistoryResult
	if len(tasks) == 0 {
		return result
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	existingURLs := make(map[string]bool, len(m.tasks))
	for _, task := range m.tasks {
		if task == nil {
			continue
		}
		if key := canonicalTaskURL(task.URL); key != "" {
			existingURLs[key] = true
		}
	}

	importedIDs := make([]int, 0, len(tasks))
	now := time.Now()
	for _, task := range tasks {
		if task == nil {
			result.Skipped++
			continue
		}
		copyTask := *task
		copyTask.URL = strings.TrimSpace(copyTask.URL)
		if copyTask.URL == "" {
			result.Skipped++
			continue
		}
		route := resolveSiteRoute(copyTask.URL, "")
		if !route.ok || route.adapter.name != "myreadingmanga" {
			result.Skipped++
			continue
		}
		key := canonicalTaskURL(copyTask.URL)
		if key != "" && existingURLs[key] {
			result.Skipped++
			continue
		}

		if copyTask.ID <= 0 || copyTask.ID == math.MaxInt || m.taskIDReservedLocked(copyTask.ID) {
			copyTask.ID = nextFreeTaskID(m.nextID, m.taskIDReservedLocked)
		}
		if key != "" {
			existingURLs[key] = true
		}

		copyTask.Title = cleanImportedHistoryText(copyTask.Title)
		copyTask.DownloadRoot = strings.TrimSpace(copyTask.DownloadRoot)
		copyTask.OutputDir = strings.TrimSpace(copyTask.OutputDir)
		copyTask.Detail = cleanImportedHistoryText(copyTask.Detail)
		copyTask.SpeedText = ""
		copyTask.ThumbnailPath = strings.TrimSpace(copyTask.ThumbnailPath)
		copyTask.Worker = "myreadingmanga"
		copyTask.WorkerSource = route.source
		copyTask.Headless = defaultHeadlessForTask(copyTask.URL, copyTask.Worker)
		copyTask.HttpOnly = false
		switch copyTask.State {
		case TaskDone:
			copyTask.Percent = 1
		case TaskError:
			result.Errors++
			result.ErrorIDs = append(result.ErrorIDs, copyTask.ID)
		case TaskQueued, TaskRunning, TaskWaitingVerification:
			copyTask.State = TaskPaused
			if copyTask.Detail == "" || strings.EqualFold(copyTask.Detail, "queued") || strings.EqualFold(copyTask.Detail, "starting task") {
				copyTask.Detail = "imported history"
			}
		case TaskPaused:
		default:
			copyTask.State = TaskPaused
			if strings.TrimSpace(copyTask.Detail) == "" {
				copyTask.Detail = "imported history"
			}
		}
		if copyTask.CreatedAt.IsZero() {
			copyTask.CreatedAt = copyTask.UpdatedAt
		}
		if copyTask.CreatedAt.IsZero() {
			copyTask.CreatedAt = now
		}
		if copyTask.UpdatedAt.IsZero() {
			copyTask.UpdatedAt = copyTask.CreatedAt
		}

		m.tasks[copyTask.ID] = &copyTask
		if copyTask.ID >= m.nextID {
			m.nextID = nextFreeTaskID(copyTask.ID+1, m.taskIDReservedLocked)
		}
		importedIDs = append(importedIDs, copyTask.ID)
		result.Imported++
	}
	if len(importedIDs) > 0 {
		m.order = append(importedIDs, m.order...)
		log.Printf("imported history tasks imported=%d skipped=%d errors=%d", result.Imported, result.Skipped, result.Errors)
		signalAppRefresh()
	}
	return result
}

func cleanImportedHistoryText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	replacements := map[string]string{
		"\u7039\u5c7e\u579a":             "完成",
		"\u940e\u7470\u672c\u9368?":      "完成",
		"\u940e\u7470\u672c\u9368\ufffd": "完成",
	}
	for old, replacement := range replacements {
		text = strings.ReplaceAll(text, old, replacement)
	}
	return strings.TrimSpace(text)
}

func (m *Manager) CloseActiveWorkers() {
	// Concurrent callers must wait for the same cleanup, not mistake an
	// emptied registry for workers having finished closing.
	m.closeWorkersOnce.Do(func() {
		m.mu.Lock()
		m.stopping = true
		daemons := m.activeWorkers
		m.activeWorkers = make(map[int]activeTaskWorker)
		m.mu.Unlock()
		m.signalScheduler()

		// Close cancels a worker before waiting for its browser. Start all
		// closes so a slow browser does not delay cancellation of others.
		var closing sync.WaitGroup
		for _, daemon := range daemons {
			if daemon == nil {
				continue
			}
			closing.Add(1)
			go func(worker activeTaskWorker) {
				defer closing.Done()
				worker.Close()
			}(daemon)
		}
		closing.Wait()
		// A task action may already have taken ownership of a worker from
		// the registry; its browser and profile still need to finish closing.
		m.workerActions.Wait()
	})
}

func (m *Manager) registerActiveWorker(id int, daemon activeTaskWorker) bool {
	if daemon == nil {
		return false
	}
	m.mu.Lock()
	task := m.tasks[id]
	if m.stopping || task == nil || (task.State != TaskRunning && task.State != TaskWaitingVerification) {
		m.mu.Unlock()
		daemon.Close()
		return false
	}
	m.activeWorkers[id] = daemon
	m.mu.Unlock()
	return true
}

func (m *Manager) unregisterActiveWorker(id int, daemon activeTaskWorker) {
	m.mu.Lock()
	if current := m.activeWorkers[id]; current == daemon {
		delete(m.activeWorkers, id)
	}
	m.mu.Unlock()
}

func (m *Manager) Snapshot() AppState {
	m.mu.Lock()
	defer m.mu.Unlock()

	tasks := make([]*Task, 0, len(m.order))
	var counts Counts
	for _, id := range m.order {
		task, ok := m.tasks[id]
		if !ok {
			continue
		}
		copyTask := *task
		tasks = append(tasks, &copyTask)
		switch task.State {
		case TaskQueued:
			counts.Queued++
		case TaskRunning:
			counts.Running++
		case TaskPaused, TaskWaitingVerification:
			counts.Paused++
		case TaskDone:
			counts.Done++
		case TaskError:
			counts.Error++
		}
	}

	return AppState{
		Tasks:       tasks,
		Queue:       counts.Queued,
		Concurrency: m.concurrency,
		Counts:      counts,
		Logs:        appLogs.Snapshot(),
		Adblock:     loadAdblockStatus(),
		NextID:      m.nextID,
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m *Manager) workerLoop() {
	for {
		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return
		}
		var id int
		if m.running < m.concurrency {
			id = m.claimTaskLocked()
		}
		if id != 0 {
			m.running++
			m.taskRuns.Add(1)
			m.mu.Unlock()
			go m.runTaskAsync(id)
			continue
		}
		m.mu.Unlock()

		select {
		case <-m.stopped:
			return
		case <-m.wake:
		}
	}
}

// claimTaskLocked serializes attempts for the same task, including its profile
// cleanup after Pause/Resume or Retry. Other queued tasks may use free slots.
func (m *Manager) claimTaskLocked() int {
	for i := 0; i < len(m.pending); {
		id := m.pending[i]
		task := m.tasks[id]
		if task != nil && task.State == TaskQueued && (m.runningIDs[id] || m.profileCleanupIDs[id] > 0) {
			i++
			continue
		}
		m.pending = append(m.pending[:i], m.pending[i+1:]...)
		if task == nil || task.State != TaskQueued {
			continue
		}
		if m.runningIDs == nil {
			m.runningIDs = make(map[int]bool)
		}
		m.runningIDs[id] = true
		task.State = TaskRunning
		return id
	}
	return 0
}

func (m *Manager) runTaskAsync(id int) {
	defer m.taskRuns.Done()
	defer func() {
		m.mu.Lock()
		delete(m.runningIDs, id)
		if m.running > 0 {
			m.running--
		}
		m.mu.Unlock()
		m.signalScheduler()
		signalAppRefresh()
	}()
	m.runTask(id)
}

func (m *Manager) signalScheduler() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func clampConcurrency(n int) int {
	if n < 1 {
		return 1
	}
	if n > 16 {
		return 16
	}
	return n
}

func (m *Manager) SetConcurrency(n int) int {
	n = clampConcurrency(n)
	m.mu.Lock()
	m.concurrency = n
	m.mu.Unlock()
	m.signalScheduler()
	signalAppRefresh()
	return n
}

func (m *Manager) Concurrency() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.concurrency
}

func (m *Manager) runTask(id int) {
	task, ok := m.taskCopy(id)
	if !ok {
		return
	}
	if task.State == TaskPaused || task.State == TaskWaitingVerification || task.State == TaskDone || task.State == TaskError {
		return
	}

	if route := resolveTaskRoute(task); route.ok {
		adapter := route.adapter
		m.runSiteTask(id, task, adapter)
		return
	}

	m.setState(id, TaskError, 0, "unsupported site: only myreadingmanga.info is configured")
}

func resolveTaskRoute(task Task) siteRoute {
	return resolveSiteRoute(task.URL, "")
}

func (m *Manager) isStopped(id int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return true
	}
	// WaitingVerification is an active worker state: the visible browser must
	// stay alive while the user completes the challenge.
	return task.State == TaskPaused || task.State == TaskError || task.State == TaskDone
}

func canTaskAction(task *Task, action string) bool {
	if task == nil {
		return false
	}
	switch action {
	case "pause":
		return task.State == TaskQueued || task.State == TaskRunning || task.State == TaskWaitingVerification
	case "resume":
		return task.State == TaskPaused
	case "retry":
		return task.State == TaskPaused || task.State == TaskDone || task.State == TaskError
	case "cancel":
		return task.State == TaskQueued || task.State == TaskRunning || task.State == TaskWaitingVerification || task.State == TaskPaused
	case "delete":
		return true
	default:
		return false
	}
}

func (m *Manager) taskCopy(id int) (Task, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return Task{}, false
	}
	return *task, true
}

func (m *Manager) setState(id int, state TaskState, percent float64, detail string) bool {
	return m.setStateWithFinalSpeed(id, state, percent, detail, "")
}

func (m *Manager) setStateWithFinalSpeed(id int, state TaskState, percent float64, detail, averageSpeed string) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	if task.State == TaskPaused {
		m.mu.Unlock()
		return false
	}
	if task.State == TaskQueued && m.runningIDs[id] {
		m.mu.Unlock()
		return false
	}
	if task.State == TaskDone || task.State == TaskError {
		m.mu.Unlock()
		return false
	}
	task.State = state
	task.Percent = percent
	task.Detail = detail
	if state != TaskRunning {
		task.SpeedText = ""
		if state == TaskDone || state == TaskError {
			task.SpeedText = strings.TrimSpace(averageSpeed)
		}
	}
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	log.Printf("task state id=%d state=%s percent=%.2f detail=%s", id, state, percent, detail)
	signalAppRefresh()
	return true
}

func (m *Manager) setStateIfCurrent(id int, current TaskState, state TaskState, percent float64, detail string) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || task.State != current {
		m.mu.Unlock()
		return false
	}
	task.State = state
	task.Percent = percent
	task.Detail = detail
	if state != TaskRunning {
		task.SpeedText = ""
	}
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	log.Printf("task state id=%d state=%s percent=%.2f detail=%s", id, state, percent, detail)
	signalAppRefresh()
	return true
}

func (m *Manager) setTaskSpeed(id int, speedText string) bool {
	speedText = strings.TrimSpace(speedText)
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || m.stopping || task.State != TaskRunning {
		m.mu.Unlock()
		return false
	}
	task.SpeedText = speedText
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	signalAppRefresh()
	return true
}

func (m *Manager) setTitle(id int, title string) bool {
	title = strings.TrimSpace(title)
	if title == "" {
		return false
	}
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	task.Title = title
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	log.Printf("task title id=%d title=%s", id, title)
	signalAppRefresh()
	return true
}

func (m *Manager) setOutputDir(id int, outputDir string) bool {
	outputDir = strings.TrimSpace(outputDir)
	if outputDir == "" {
		return false
	}
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	task.OutputDir = outputDir
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	log.Printf("task output dir id=%d output=%s", id, outputDir)
	signalAppRefresh()
	return true
}

func (m *Manager) setThumbnailPath(id int, thumbnailPath string) bool {
	thumbnailPath = portableResourcePath(thumbnailPath)
	if thumbnailPath == "" {
		return false
	}
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	task.ThumbnailPath = thumbnailPath
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	log.Printf("task thumbnail id=%d thumb=%s", id, thumbnailPath)
	signalAppRefresh()
	return true
}

func (m *Manager) Pause(id int) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || m.stopping || task.State == TaskPaused || task.State == TaskDone || task.State == TaskError {
		m.mu.Unlock()
		return false
	}
	daemon := m.activeWorkers[id]
	if daemon != nil {
		m.workerActions.Add(1)
		defer m.workerActions.Done()
		delete(m.activeWorkers, id)
	}
	task.State = TaskPaused
	m.pending = removeTaskID(m.pending, id)
	task.Detail = "paused"
	task.SpeedText = ""
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	if daemon != nil {
		daemon.Close()
	}
	log.Printf("task paused id=%d", id)
	signalAppRefresh()
	return true
}

func (m *Manager) Resume(id int) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || m.stopping || task.State != TaskPaused {
		m.mu.Unlock()
		return false
	}
	task.State = TaskQueued
	task.Detail = "resumed"
	task.SpeedText = ""
	task.UpdatedAt = time.Now()
	m.pending = append(m.pending, id)
	m.mu.Unlock()

	log.Printf("task resumed id=%d", id)
	signalAppRefresh()
	m.signalScheduler()
	return true
}

func (m *Manager) Retry(id int) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || m.stopping || m.profileCleanupIDs[id] > 0 {
		m.mu.Unlock()
		return false
	}
	if task.State == TaskQueued || task.State == TaskRunning || task.State == TaskWaitingVerification {
		m.mu.Unlock()
		return false
	}
	m.workerActions.Add(1)
	defer m.workerActions.Done()
	daemon := m.activeWorkers[id]
	if daemon != nil {
		delete(m.activeWorkers, id)
	}
	worker := task.Worker
	m.pending = removeTaskID(m.pending, id)
	// Publish the requested state before waiting on browser cleanup. A later
	// cancellation or pause must not be overwritten when cleanup returns.
	m.profileCleanupIDs[id]++
	task.State = TaskQueued
	task.Percent = 0
	task.Detail = "retry queued"
	task.SpeedText = ""
	task.UpdatedAt = time.Now()
	m.mu.Unlock()
	signalAppRefresh()

	if daemon != nil {
		daemon.Close()
	}
	if err := cleanupTaskBrowserProfiles(id, worker); err != nil {
		log.Printf("task retry cleanup failed id=%d worker=%s err=%v", id, worker, err)
	}

	m.mu.Lock()
	m.finishProfileCleanupLocked(id)
	ready := !m.stopping && m.tasks[id] == task && task.State == TaskQueued
	if ready && !slices.Contains(m.pending, id) {
		// A Pause/Resume during cleanup may already have registered this ID.
		m.pending = append(m.pending, id)
	}
	m.mu.Unlock()
	m.signalScheduler()
	if !ready {
		return false
	}

	log.Printf("task retry queued id=%d", id)
	return true
}

func (m *Manager) finishProfileCleanupLocked(id int) {
	if m.profileCleanupIDs[id] > 1 {
		m.profileCleanupIDs[id]--
	} else {
		delete(m.profileCleanupIDs, id)
	}
}

func (m *Manager) Cancel(id int) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || m.stopping || task.State == TaskDone || task.State == TaskError {
		m.mu.Unlock()
		return false
	}
	m.workerActions.Add(1)
	defer m.workerActions.Done()
	daemon := m.activeWorkers[id]
	if daemon != nil {
		delete(m.activeWorkers, id)
	}
	m.profileCleanupIDs[id]++
	task.State = TaskError
	task.Detail = "cancelled"
	m.pending = removeTaskID(m.pending, id)
	task.UpdatedAt = time.Now()
	task.Percent = 0
	task.SpeedText = ""
	m.mu.Unlock()
	signalAppRefresh()
	if daemon != nil {
		daemon.Close()
	}
	if err := cleanupTaskBrowserProfiles(id, task.Worker); err != nil {
		log.Printf("task cancel cleanup failed id=%d worker=%s err=%v", id, task.Worker, err)
	}
	m.mu.Lock()
	m.finishProfileCleanupLocked(id)
	m.mu.Unlock()
	m.signalScheduler()
	log.Printf("task cancelled id=%d", id)
	signalAppRefresh()
	return true
}

func (m *Manager) Delete(id int) bool {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok || m.stopping {
		m.mu.Unlock()
		return false
	}
	m.workerActions.Add(1)
	defer m.workerActions.Done()
	daemon := m.activeWorkers[id]
	if daemon != nil {
		delete(m.activeWorkers, id)
	}
	m.profileCleanupIDs[id]++
	delete(m.tasks, id)
	m.order = removeTaskID(m.order, id)
	m.pending = removeTaskID(m.pending, id)
	m.mu.Unlock()
	if daemon != nil {
		daemon.Close()
	}
	if err := cleanupTaskBrowserProfiles(id, task.Worker); err != nil {
		log.Printf("task delete cleanup failed id=%d worker=%s err=%v", id, task.Worker, err)
	}
	m.mu.Lock()
	m.finishProfileCleanupLocked(id)
	m.mu.Unlock()
	log.Printf("task deleted id=%d", id)
	signalAppRefresh()
	m.signalScheduler()
	return true
}

func (m *Manager) applyTaskAction(id int, action string) bool {
	switch action {
	case "pause":
		return m.Pause(id)
	case "resume":
		return m.Resume(id)
	case "retry":
		return m.Retry(id)
	case "cancel":
		return m.Cancel(id)
	case "delete":
		return m.Delete(id)
	default:
		return false
	}
}

func (m *Manager) ApplyTaskActionBatch(ids []int, action string) (okCount int) {
	for _, id := range ids {
		if m.applyTaskAction(id, action) {
			okCount++
		}
	}
	return okCount
}

func (m *Manager) Quit() {
	m.quitOnce.Do(func() {
		m.CloseActiveWorkers()
		// A registered control can be closed before its browser factory
		// returns, and the run still owns the late browser and final cleanup.
		// CloseActiveWorkers has set stopping, so no more runs can be added.
		m.taskRuns.Wait()
		close(m.stopped)
	})
}

func setupLogging() {
	bootstrapTrace("setupLogging start")
	logDir := filepath.Join(projectRootDir(), "logs")
	_ = os.MkdirAll(logDir, 0o755)
	// A windowsgui binary has no valid stdout handle. io.MultiWriter stops at
	// the first failed writer, so putting os.Stdout first silently prevented
	// both the in-app buffer and the file log from receiving any entry.
	writers := []io.Writer{appLogs}
	if file, err := os.OpenFile(filepath.Join(logDir, "comic_downloader.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		appLogFile = file
		writers = append(writers, file)
		bootstrapTrace("setupLogging log file ready: %s", file.Name())
	} else {
		bootstrapTrace("setupLogging log file open failed: %v", err)
	}
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(io.MultiWriter(writers...))
	bootstrapTrace("setupLogging done")
}

func main() {
	bootstrapTrace("main start")
	setupLogging()
	rand.Seed(time.Now().UnixNano())

	stateLock, err := lockAppStateDirectory(runtimeRootDir())
	if err != nil {
		log.Printf("state directory lock failed (another copy may be open): %v", err)
		return
	}
	defer unlockAppStateDirectory(stateLock)

	persistedState, err := loadPersistedAppState()
	if err != nil {
		log.Printf("state load failed: %v", err)
		persistedStateReadOnly.Store(true)
	}
	if persistedState != nil {
		setChromiumPath(strings.TrimSpace(persistedState.UI.ChromiumPath))
		setBrowserSettings(browserSettings{Path: persistedState.UI.BrowserPath, Engine: persistedState.UI.BrowserEngine})
	}
	logStartupDiagnostics()
	bootstrapTrace("after diagnostics")
	manager := NewManager()
	defer manager.Quit()
	manager.RestoreFromPersistedState(persistedState)
	manager.Start()

	if err := runNativeUI(manager, persistedState); err != nil {
		bootstrapTrace("runNativeUI error: %v", err)
		log.Fatalf("ui: %v", err)
	}
	bootstrapTrace("main exit clean")
}

func logStartupDiagnostics() {
	wd, _ := os.Getwd()
	exe, _ := os.Executable()
	log.Printf("startup cwd=%s exe=%s", wd, exe)
	log.Printf("startup cmdline=%s", strings.Join(os.Args, " "))
	log.Printf("startup projectRoot=%s runtimeRoot=%s", projectRootDir(), runtimeRootDir())
	log.Printf("startup logFile=%s", filepath.Join(projectRootDir(), "logs", "comic_downloader.log"))
	log.Printf("startup python bundled=%s", bundledPythonExecutable())
	log.Printf("startup chromium bundled=%s", bundledChromiumPath())
	log.Printf("startup chromium active=%s", currentChromiumPath())
	log.Printf("startup python candidates=%v", pythonBinCandidates())
	log.Printf("startup myreading engine=%s config=%s", loadMyreadingConfig().Engine, resourcePath("config.json"))
}

func taskHost(rawURL string) string {
	u, err := parseTaskWebURL(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func intFromAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case json.Number:
		i, _ := t.Int64()
		return int(i)
	case string:
		var n int
		_, _ = fmt.Sscanf(strings.TrimSpace(t), "%d", &n)
		return n
	default:
		return 0
	}
}

func runPythonWorkerJSON(script string, payload map[string]any) (map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	pythonBins := pythonBinCandidates()
	var lastErr error
	for _, bin := range pythonBins {
		if bin == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		cmd := exec.CommandContext(ctx, bin, script, "--input-json", string(data))
		cmd.SysProcAttr = hiddenSysProcAttr()
		cmd.Dir = projectRootDir()
		cmd.Env = append(os.Environ(),
			"PYTHONUTF8=1",
			"PYTHONIOENCODING=utf-8",
		)
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("%s stdout pipe: %w", bin, err)
			continue
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("%s stderr pipe: %w", bin, err)
			continue
		}
		if err := cmd.Start(); err != nil {
			cancel()
			lastErr = fmt.Errorf("%s: %w", bin, err)
			continue
		}

		stderrDone := make(chan struct{})
		go func() {
			defer close(stderrDone)
			scanner := bufio.NewScanner(stderrPipe)
			scanner.Buffer(make([]byte, 1024), 1024*1024)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line != "" {
					log.Printf("[worker] %s", line)
				}
			}
			if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
				log.Printf("[worker] stderr scan error: %v", err)
			}
		}()

		out, readErr := io.ReadAll(stdoutPipe)
		waitErr := cmd.Wait()
		cancel()
		<-stderrDone

		if readErr != nil {
			lastErr = fmt.Errorf("%s stdout read: %w", bin, readErr)
			continue
		}
		if waitErr != nil {
			lastErr = fmt.Errorf("%s: %w; output=%s", bin, waitErr, strings.TrimSpace(string(out)))
			continue
		}
		var result map[string]any
		if err := json.Unmarshal(out, &result); err != nil {
			trimmed := strings.TrimSpace(string(out))
			start := strings.LastIndex(trimmed, "{")
			if start >= 0 {
				if err2 := json.Unmarshal([]byte(trimmed[start:]), &result); err2 == nil {
					return result, nil
				}
			}
			return nil, fmt.Errorf("parse worker output: %w; output=%s", err, trimmed)
		}
		return result, nil
	}
	if lastErr == nil {
		lastErr = errors.New("python worker failed")
	}
	return nil, lastErr
}

type siteWorkerDaemon struct {
	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	stderrDone chan struct{}
	bin        string
	label      string
	progress   atomic.Pointer[workerProgressHook]
}

type workerProgressHook func(percent float64, detail string)

func (d *siteWorkerDaemon) setProgressHook(fn workerProgressHook) {
	if fn == nil {
		d.progress.Store(nil)
		return
	}
	hook := fn
	d.progress.Store(&hook)
}

func (d *siteWorkerDaemon) clearProgressHook() {
	d.progress.Store(nil)
}

func (d *siteWorkerDaemon) Run(script string, payload map[string]any, browserPath, runtimeRoot string, headless bool, browserUserDataPath string) (map[string]any, error) {
	defer d.clearProgressHook()
	for attempt := 0; attempt < 2; attempt++ {
		if err := d.ensureStarted(script, browserPath, runtimeRoot, headless, browserUserDataPath); err != nil {
			return nil, err
		}

		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		d.mu.Lock()
		stdin := d.stdin
		stdout := d.stdout
		d.mu.Unlock()
		if stdin == nil || stdout == nil {
			return nil, errors.New("worker daemon unavailable")
		}
		if _, err := stdin.Write(append(data, '\n')); err != nil {
			d.Close()
			if attempt == 0 {
				continue
			}
			return nil, err
		}

		result, err := d.readWorkerResult(stdout)
		if err != nil {
			d.Close()
			if attempt == 0 {
				continue
			}
			return nil, err
		}
		return result, nil
	}
	return nil, errors.New("worker daemon unavailable")
}

func (d *siteWorkerDaemon) ensureStarted(script, browserPath, runtimeRoot string, headless bool, browserUserDataPath string) error {
	bin := ""
	for _, candidate := range pythonBinCandidates() {
		if candidate != "" {
			bin = candidate
			break
		}
	}
	if bin == "" {
		return errors.New("no python interpreter with DrissionPage available")
	}
	d.mu.Lock()
	if d.cmd != nil {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()
	label := d.label
	if label == "" {
		label = "worker"
	}
	log.Printf("%s daemon python selected: %s", label, bin)

	if browserUserDataPath != "" {
		log.Printf("%s daemon launching: script=%s browserPath=%s headless=%v browserUserDataPath=%s", label, script, browserPath, headless, browserUserDataPath)
	} else {
		log.Printf("%s daemon launching: script=%s browserPath=%s headless=%v", label, script, browserPath, headless)
	}
	args := []string{script, "--serve"}
	if browserPath != "" {
		args = append(args, "--browser-path", browserPath)
	}
	if runtimeRoot != "" {
		args = append(args, "--runtime-root", runtimeRoot)
	}
	if headless {
		args = append(args, "--headless")
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = projectRootDir()
	cmd.Env = append(os.Environ(),
		"PYTHONUTF8=1",
		"PYTHONIOENCODING=utf-8",
	)
	if browserUserDataPath != "" {
		cmd.Env = append(cmd.Env, "COMIC_DOWNLOADER_BROWSER_USER_DATA_PATH="+browserUserDataPath)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000,
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return err
	}

	var stderrMu sync.Mutex
	stderrLines := make([]string, 0, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 1024), 1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line != "" {
				stderrMu.Lock()
				stderrLines = append(stderrLines, line)
				stderrMu.Unlock()
				d.emitProgressFromLog(line)
				log.Printf("[%s-worker] %s", label, line)
			}
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
			log.Printf("[%s-worker] stderr scan error: %v", label, err)
		}
	}()

	reader := bufio.NewReader(stdoutPipe)
	d.mu.Lock()
	if d.cmd != nil {
		d.mu.Unlock()
		_ = stdinPipe.Close()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return errors.New("worker daemon already started")
	}
	d.bin = bin
	d.cmd = cmd
	d.stdin = stdinPipe
	d.stdout = reader
	d.stderrDone = done
	d.mu.Unlock()
	log.Printf("%s daemon started bin=%s script=%s", label, bin, script)
	return nil
}

func (d *siteWorkerDaemon) readWorkerResult(stdout *bufio.Reader) (map[string]any, error) {
	for {
		line, err := stdout.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		result := make(map[string]any)
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			continue
		}
		if ready, _ := result["ready"].(bool); ready {
			continue
		}
		return result, nil
	}
}

func (d *siteWorkerDaemon) emitProgressFromLog(line string) {
	hook := workerProgressHook(nil)
	if ptr := d.progress.Load(); ptr != nil && *ptr != nil {
		hook = *ptr
	}
	if hook == nil {
		return
	}
	percent, detail, ok := parseWorkerProgressLine(line)
	if !ok {
		return
	}
	hook(percent, detail)
}

func parseWorkerProgressLine(line string) (float64, string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return 0, "", false
	}
	if percent, detail, ok := parseWorkerTraceProgressLine(line); ok {
		return percent, detail, true
	}
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return 0, "", false
	}
	if fields[0] != "reader" {
		return 0, "", false
	}
	if fields[1] != "saved" && fields[1] != "failed" {
		return 0, "", false
	}
	token := strings.TrimSuffix(fields[2], ":")
	parts := strings.Split(token, "/")
	if len(parts) != 2 {
		return 0, "", false
	}
	done, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	total, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || total <= 0 {
		return 0, "", false
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	frac := float64(done) / float64(total)
	percent := 0.12 + 0.84*frac
	if percent < 0.12 {
		percent = 0.12
	}
	if percent > 0.96 {
		percent = 0.96
	}
	detail := fmt.Sprintf("downloading images %d/%d", done, total)
	return percent, detail, true
}

func parseWorkerTraceProgressLine(line string) (float64, string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(line))
	switch {
	case strings.HasPrefix(normalized, "flow content snapshot:"):
		if strings.Contains(normalized, "blocked=true") {
			return 0.08, "checking verification", true
		}
		return 0.12, "verification checked", true
	case strings.HasPrefix(normalized, "flow verification poll:"):
		return 0.10, "waiting for verification", true
	case strings.HasPrefix(normalized, "flow verification cleared"):
		return 0.16, "verification cleared", true
	case strings.HasPrefix(normalized, "summary page get start"):
		return 0.12, "opening summary page", true
	case strings.HasPrefix(normalized, "summary page get done"):
		return 0.16, "summary page loaded", true
	case strings.HasPrefix(normalized, "summary page html captured"):
		return 0.20, "summary page captured", true
	case strings.HasPrefix(normalized, "article page loaded"):
		return 0.18, "article page loaded", true
	case strings.HasPrefix(normalized, "article page parsed"):
		return 0.22, "article page parsed", true
	case strings.HasPrefix(normalized, "reader page loaded"):
		return 0.26, "reader page loaded", true
	case strings.HasPrefix(normalized, "reader page after 100%"):
		return 0.32, "reader page expanded", true
	case strings.HasPrefix(normalized, "reader image scan start"):
		return 0.34, "scanning reader images", true
	case strings.HasPrefix(normalized, "reader warmup start"):
		return 0.36, "warming reader images", true
	case strings.HasPrefix(normalized, "reader warmup round"):
		round, total := parseCounterLine(normalized, "reader warmup round")
		if total > 0 {
			frac := float64(round) / float64(total)
			percent := 0.36 + 0.34*frac
			if percent > 0.70 {
				percent = 0.70
			}
			return percent, fmt.Sprintf("warming reader images %d/%d", round, total), true
		}
		return 0.38, "warming reader images", true
	case strings.HasPrefix(normalized, "reader image urls collected"):
		return 0.70, "reader images collected", true
	case strings.HasPrefix(normalized, "reader download queue start"):
		return 0.70, "preparing downloads", true
	case strings.HasPrefix(normalized, "reader queue "):
		done, total := parseCounterLine(normalized, "reader queue")
		if total > 0 {
			frac := float64(done) / float64(total)
			percent := 0.70 + 0.05*frac
			if percent > 0.75 {
				percent = 0.75
			}
			if percent < 0.70 {
				percent = 0.70
			}
			return percent, fmt.Sprintf("queuing images %d/%d", done, total), true
		}
		return 0.70, "queuing images", true
	case strings.HasPrefix(normalized, "reader saved ") || strings.HasPrefix(normalized, "reader failed "):
		done, total := parseCounterLine(normalized, "reader saved")
		if total <= 0 {
			done, total = parseCounterLine(normalized, "reader failed")
		}
		if total > 0 {
			frac := float64(done) / float64(total)
			percent := 0.75 + 0.24*frac
			if percent > 0.99 {
				percent = 0.99
			}
			if percent < 0.75 {
				percent = 0.75
			}
			if strings.Contains(normalized, "reader failed ") {
				return percent, fmt.Sprintf("downloading images %d/%d", done, total), true
			}
			return percent, fmt.Sprintf("downloading images %d/%d", done, total), true
		}
		return 0.80, "downloading images", true
	case strings.HasPrefix(normalized, "reader done"):
		return 1.0, "download complete", true
	default:
		return 0, "", false
	}
}

func parseCounterLine(line, prefix string) (int, int) {
	idx := strings.Index(strings.ToLower(strings.TrimSpace(line)), prefix)
	if idx < 0 {
		return 0, 0
	}
	rest := strings.TrimSpace(line[idx+len(prefix):])
	if rest == "" {
		return 0, 0
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return 0, 0
	}
	token := strings.Trim(fields[0], ":")
	parts := strings.Split(token, "/")
	if len(parts) != 2 {
		return 0, 0
	}
	done, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	total, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || total <= 0 {
		return 0, 0
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	return done, total
}

func (d *siteWorkerDaemon) closeLocked() {
	if d.stdin != nil {
		_ = d.stdin.Close()
	}
	if d.cmd != nil && d.cmd.Process != nil {
		if runtime.GOOS == "windows" {
			killTree := exec.Command("taskkill", "/PID", strconv.Itoa(d.cmd.Process.Pid), "/T", "/F")
			killTree.SysProcAttr = hiddenSysProcAttr()
			_ = killTree.Run()
		}
		_ = d.cmd.Process.Kill()
		_, _ = d.cmd.Process.Wait()
	}
	d.cmd = nil
	d.stdin = nil
	d.stdout = nil
	d.stderrDone = nil
	d.bin = ""
}

func (d *siteWorkerDaemon) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closeLocked()
}

func projectRootDir() string {
	if exe, err := os.Executable(); err == nil {
		if dir := filepath.Dir(exe); dir != "" && looksLikePortableBundle(dir) {
			return dir
		}
	}
	if wd, err := os.Getwd(); err == nil {
		if root := projectRootAt(wd); root != "" {
			return root
		}
	}
	if exe, err := os.Executable(); err == nil {
		if dir := filepath.Dir(exe); dir != "" {
			if root := findProjectRootUpward(dir); root != "" {
				return root
			}
			return dir
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func findProjectRootUpward(start string) string {
	dir := filepath.Clean(strings.TrimSpace(start))
	for dir != "" {
		if root := projectRootAt(dir); root != "" {
			return root
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

const projectSourceDir = "src"

func hasSourceModule(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, projectSourceDir, "go.mod"))
	return err == nil && info.Mode().IsRegular()
}

func projectRootAt(dir string) string {
	if strings.EqualFold(filepath.Base(dir), projectSourceDir) && hasSourceModule(filepath.Dir(dir)) {
		return filepath.Dir(dir)
	}
	if hasSourceModule(dir) {
		return dir
	}
	for _, name := range []string{"go.mod", "workers"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return dir
		}
	}
	return ""
}

func looksLikePortableBundle(dir string) bool {
	if dir == "" {
		return false
	}
	for _, name := range []string{"Comic_PC.exe", "runtime", "workers"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

func resourcePath(parts ...string) string {
	rel := filepath.Join(parts...)
	if filepath.IsAbs(rel) {
		return rel
	}
	seen := make(map[string]bool)
	bases := []string{}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if looksLikePortableBundle(exeDir) {
			bases = append(bases, exeDir)
		}
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		bases = append(bases, wd)
	}
	if base := projectRootDir(); base != "" {
		bases = append(bases, base)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		for exeDir != "" {
			bases = append(bases, exeDir)
			parent := filepath.Dir(exeDir)
			if parent == exeDir {
				break
			}
			exeDir = parent
		}
	}
	for _, base := range bases {
		base = filepath.Clean(base)
		if base == "" || seen[strings.ToLower(base)] {
			continue
		}
		seen[strings.ToLower(base)] = true
		candidate := filepath.Join(base, rel)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if (rel == "config.json" || strings.HasPrefix(rel, "assets"+string(filepath.Separator))) && hasSourceModule(base) {
			candidate = filepath.Join(base, projectSourceDir, rel)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	base := projectRootDir()
	candidate := filepath.Join(base, rel)
	return candidate
}

func runtimeRootDir() string {
	// Runtime state belongs to the selected project/portable root. Resource
	// lookup may discover a legacy bin/runtime directory and must not redirect
	// new state, profiles, or downloads back there.
	return filepath.Join(projectRootDir(), "runtime")
}

func portableResourcePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	root := projectRootDir()
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return filepath.Clean(path)
	}
	return filepath.Clean(rel)
}

func resolveTaskAssetPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		return resolveRelativeTaskAssetPath(path)
	}
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return path
	}
	parts := strings.Split(filepath.Clean(path), string(filepath.Separator))
	for index, part := range parts {
		if strings.EqualFold(part, "runtime") && index+1 < len(parts) {
			return resolveRelativeTaskAssetPath(filepath.Join(parts[index:]...))
		}
	}
	return path
}

func resolveRelativeTaskAssetPath(path string) string {
	// portableResourcePath stores these paths relative to the project root,
	// which may differ from the process's current directory.
	candidate := filepath.Join(projectRootDir(), path)
	if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
		return candidate
	}
	return resourcePath(path)
}

func defaultBrowserUserDataSource(browserPath string) string {
	localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	if localAppData == "" {
		localAppData = strings.TrimSpace(os.Getenv("APPDATA"))
	}
	if localAppData == "" {
		return ""
	}
	browserText := strings.ToLower(strings.TrimSpace(browserPath))
	browserName := strings.ToLower(filepath.Base(strings.TrimSpace(browserPath)))

	brandParts := []string{"Chromium"}
	switch {
	case strings.Contains(browserText, "msedge") || browserName == "msedge.exe" || strings.Contains(browserText, "microsoft edge"):
		brandParts = []string{"Microsoft", "Edge"}
	case strings.Contains(browserText, "brave") || browserName == "brave.exe":
		brandParts = []string{"BraveSoftware", "Brave-Browser"}
	case (strings.Contains(browserText, "chrome") && !strings.Contains(browserText, "chromium")) || browserName == "google-chrome.exe":
		brandParts = []string{"Google", "Chrome"}
	}

	parts := append([]string{localAppData}, brandParts...)
	parts = append(parts, "User Data")
	return filepath.Join(parts...)
}

func taskBrowserProfileRoot(worker string, taskID int) string {
	return filepath.Join(runtimeRootDir(), "browser-profiles", sanitizePathSegment(worker), fmt.Sprintf("task-%d", taskID))
}

func taskBrowserProfileDir(worker string, taskID int, purpose string) string {
	return filepath.Join(taskBrowserProfileRoot(worker, taskID), sanitizePathSegment(purpose))
}

func verifiedBrowserProfileDir(worker string) string {
	return filepath.Join(runtimeRootDir(), "browser-profiles", sanitizePathSegment(worker), "verified-base")
}

type browserProfileReadyMarker struct {
	Source          string `json:"source"`
	SourceFreshness int64  `json:"sourceFreshness"`
	BrowserMajor    uint32 `json:"browserMajor,omitempty"`
	VerifiedAt      int64  `json:"verifiedAt,omitempty"`
	Generation      uint64 `json:"generation,omitempty"`
}

func browserProfileSourceExists(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	if info, err := os.Stat(filepath.Join(path, "Local State")); err == nil && !info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(path, "Default")); err == nil && info.IsDir() {
		return true
	}
	return false
}

func browserProfileFreshness(path string) time.Time {
	var latest time.Time
	for _, rel := range []string{"Local State", filepath.Join("Default", "Network", "Cookies"), filepath.Join("Default", "Cookies")} {
		if info, err := os.Stat(filepath.Join(path, rel)); err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

func (marker browserProfileReadyMarker) matches(source string) bool {
	if !strings.EqualFold(filepath.Clean(marker.Source), filepath.Clean(source)) {
		return false
	}
	return browserProfileFreshness(source).UnixNano() <= marker.SourceFreshness
}

func browserProfileSeedSource(worker, browserPath string) (string, error) {
	machine := defaultBrowserUserDataSource(browserPath)
	if browserProfileSourceExists(machine) {
		return machine, nil
	}
	verified := verifiedBrowserProfileDir(worker)
	if err := recoverBrowserProfileSwap(verified); err != nil {
		return "", err
	}
	marker, err := loadBrowserProfileReadyMarker(verified)
	if err != nil {
		return "", err
	}
	if marker != nil {
		return verified, nil
	}
	return "", nil
}

var browserProfileOperationMu sync.Mutex

// discardBrowserSessionRestore removes only Chrome's open-window/tab recovery
// records from a per-task profile. Authentication state (Cookies, Local
// Storage, IndexedDB, etc.) remains intact, but a retried download cannot
// restore every verification window left by the preceding run.
func discardBrowserSessionRestore(profile string) error {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return nil
	}
	return filepath.Walk(profile, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if path == profile || info == nil {
			return nil
		}
		name := strings.ToLower(info.Name())
		if info.IsDir() && name == "sessions" {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			return filepath.SkipDir
		}
		if !info.IsDir() {
			switch name {
			case "current session", "current tabs", "last session", "last tabs":
				return os.Remove(path)
			}
		}
		return nil
	})
}

func shouldSkipBrowserProfileEntry(name string, isDir bool) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "singleton") || lower == "devtoolsactiveport" || lower == "lockfile" || lower == ".profile-ready" {
		return true
	}
	if isDir {
		switch lower {
		case "cache", "code cache", "gpucache", "grshadercache", "shadercache", "dawncache", "dawngraphitecache", "graphitedawncache", "gpupersistentcache", "crashpad", "browsermetrics", "component_crx_cache", "extensions_crx_cache":
			return true
		}
	}
	return false
}

func cloneBrowserProfileTree(src, dst string) error {
	src = strings.TrimSpace(src)
	dst = strings.TrimSpace(dst)
	if dst == "" {
		return nil
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	if src == "" {
		return nil
	}
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("read browser profile source %q: %w", src, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("browser profile source is not a directory: %q", src)
	}

	if err := filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info == nil {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := info.Name()
		if shouldSkipBrowserProfileEntry(name, info.IsDir()) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			if err := os.MkdirAll(target, info.Mode().Perm()); err != nil {
				return err
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			// Do not follow links out of a user-data directory while cloning it.
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := copyBrowserProfileFile(path, target, info.Mode().Perm()); err != nil {
			return fmt.Errorf("copy profile entry %s: %w", rel, err)
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func copyBrowserProfileFile(src, dst string, mode os.FileMode) error {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
		}
		in, err := os.Open(src)
		if err != nil {
			lastErr = err
			continue
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			_ = in.Close()
			lastErr = err
			continue
		}
		_, copyErr := io.Copy(out, in)
		inErr := in.Close()
		outErr := out.Close()
		if copyErr == nil && inErr == nil && outErr == nil {
			return nil
		}
		_ = os.Remove(dst)
		switch {
		case copyErr != nil:
			lastErr = copyErr
		case inErr != nil:
			lastErr = inErr
		default:
			lastErr = outErr
		}
	}
	return lastErr
}

func cloneBrowserProfileTreeAtomic(src, dst string) error {
	return replaceBrowserProfileTree(src, dst, os.Rename)
}

func replaceBrowserProfileTree(src, dst string, rename func(string, string) error) error {
	return replaceBrowserProfileTreeWithMarker(src, dst, rename, browserProfileReadyMarker{})
}

func replaceBrowserProfileTreeWithMarker(src, dst string, rename func(string, string) error, marker browserProfileReadyMarker) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := recoverBrowserProfileSwap(dst); err != nil {
		return err
	}
	transaction, err := os.MkdirTemp(filepath.Dir(dst), browserProfileSwapPrefix(dst)+"*")
	if err != nil {
		return err
	}
	staging := filepath.Join(transaction, "next")
	backup := filepath.Join(transaction, "previous")
	keep := false
	defer func() {
		if !keep {
			if err := os.RemoveAll(transaction); err != nil {
				log.Printf("browser profile staging cleanup failed: %v", err)
			}
		}
	}()
	if err := cloneBrowserProfileTree(src, staging); err != nil {
		return err
	}
	marker.Source = filepath.Clean(src)
	marker.SourceFreshness = browserProfileFreshness(src).UnixNano()
	rawMarker, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, ".profile-ready"), append(rawMarker, '\n'), 0o644); err != nil {
		return err
	}
	keep, err = swapChromiumDir(dst, staging, backup, rename)
	if err != nil {
		return fmt.Errorf("replace browser profile %q: %w", dst, err)
	}
	return nil
}

func ensureTaskBrowserProfile(taskID int, worker, purpose, browserPath, sourceOverride string, force bool) (string, error) {
	browserProfileOperationMu.Lock()
	defer browserProfileOperationMu.Unlock()
	return ensureTaskBrowserProfileLocked(taskID, worker, purpose, browserPath, sourceOverride, force, false)
}

func ensureTaskBrowserProfileLocked(taskID int, worker, purpose, browserPath, sourceOverride string, force, resolvedSource bool) (string, error) {
	worker = sanitizePathSegment(worker)
	purpose = sanitizePathSegment(purpose)
	if purpose == "" {
		purpose = "content"
	}
	dest := taskBrowserProfileDir(worker, taskID, purpose)
	if err := recoverBrowserProfileSwap(dest); err != nil {
		return "", err
	}
	source := strings.TrimSpace(sourceOverride)
	if source == "" && !resolvedSource && purpose == "content" {
		var err error
		source, err = browserProfileSeedSource(worker, browserPath)
		if err != nil {
			return "", err
		}
	}
	if !force {
		marker, err := loadBrowserProfileReadyMarker(dest)
		if err != nil {
			return "", err
		}
		if marker != nil && ((!resolvedSource && source == "") || marker.matches(source)) {
			if err := discardBrowserSessionRestore(dest); err != nil {
				return "", fmt.Errorf("discard browser session restore: %w", err)
			}
			return dest, nil
		}
	}
	if source == "" && !resolvedSource && purpose != "content" {
		if candidate := defaultBrowserUserDataSource(browserPath); browserProfileSourceExists(candidate) {
			source = candidate
		}
	}
	if source == "" {
		if err := cloneBrowserProfileTreeAtomic("", dest); err != nil {
			return "", err
		}
		if err := discardBrowserSessionRestore(dest); err != nil {
			return "", fmt.Errorf("discard browser session restore: %w", err)
		}
		return dest, nil
	}
	if err := cloneBrowserProfileTreeAtomic(source, dest); err != nil {
		return "", err
	}
	if err := discardBrowserSessionRestore(dest); err != nil {
		return "", fmt.Errorf("discard browser session restore: %w", err)
	}
	return dest, nil
}

func updateVerifiedBrowserProfile(worker, source string) (string, error) {
	browserProfileOperationMu.Lock()
	defer browserProfileOperationMu.Unlock()
	dest := verifiedBrowserProfileDir(worker)
	if err := cloneBrowserProfileTreeAtomic(source, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// updateMachineBrowserProfile publishes verification state captured in a
// per-task browser back to the real Chromium user-data directory. Unlike task
// profiles, the machine profile must not contain our .profile-ready marker.
func updateMachineBrowserProfile(browserPath, source string) (string, error) {
	browserProfileOperationMu.Lock()
	defer browserProfileOperationMu.Unlock()
	dest := strings.TrimSpace(defaultBrowserUserDataSource(browserPath))
	if dest == "" {
		return "", fmt.Errorf("machine browser profile path unavailable")
	}
	staging := fmt.Sprintf("%s.staging-%d-%d", dest, os.Getpid(), time.Now().UnixNano())
	_ = os.RemoveAll(staging)
	defer os.RemoveAll(staging)
	if err := cloneBrowserProfileTree(source, staging); err != nil {
		return "", err
	}
	_ = os.Remove(filepath.Join(staging, ".profile-ready"))
	backup := fmt.Sprintf("%s.backup-%d-%d", dest, os.Getpid(), time.Now().UnixNano())
	_ = os.RemoveAll(backup)
	hadDest := false
	if _, err := os.Stat(dest); err == nil {
		if err := os.Rename(dest, backup); err != nil {
			return "", err
		}
		hadDest = true
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(staging, dest); err != nil {
		if hadDest {
			_ = os.Rename(backup, dest)
		}
		return "", err
	}
	if hadDest {
		_ = os.RemoveAll(backup)
	}
	return dest, nil
}

// quiesceBrowserProfile terminates only Chromium processes whose command line
// references this exact per-task profile. The Python worker may exit before its
// browser child, so killing only the worker process tree is not sufficient.
func quiesceBrowserProfile(profilePath string) error {
	return quiesceBrowserProfiles(profilePath, false)
}

const browserProfileCleanupScript = `
$profile = [IO.Path]::GetFullPath($env:COMIC_PROFILE_PATH).TrimEnd('\')
$includeChildren = $env:COMIC_PROFILE_CHILDREN -eq 'true'
$argument = '(?i)(?<!\S)(?:"--user-data-dir=([^"]+)"|--user-data-dir(?:=|\s+)(?:"([^"]+)"|([^\s"]+)))(?=\s|$)'
$clock = [Diagnostics.Stopwatch]::StartNew()
$attempted = $false
while ($true) {
    $owned = @(Get-CimInstance Win32_Process -Filter "Name='chrome.exe' OR Name='chromium.exe' OR Name='msedge.exe' OR Name='brave.exe'" -ErrorAction Stop | Where-Object {
        $match = [regex]::Match([string]$_.CommandLine, $argument)
        if (!$match.Success) { return $false }
        $arg = $(if ($match.Groups[1].Success) { $match.Groups[1].Value } elseif ($match.Groups[2].Success) { $match.Groups[2].Value } else { $match.Groups[3].Value })
        if (![IO.Path]::IsPathRooted($arg)) { return $false }
        try { $dir = [IO.Path]::GetFullPath($arg).TrimEnd('\') } catch { return $false }
        return [string]::Equals($dir, $profile, [StringComparison]::OrdinalIgnoreCase) -or
            ($includeChildren -and $dir.StartsWith($profile + '\', [StringComparison]::OrdinalIgnoreCase))
    })
    if ($owned.Count -eq 0) { exit 0 }
    # Even if CIM uses up the soft budget on the first scan, try one
    # stop and confirm the result. The Go caller still enforces its hard deadline.
    if ($attempted -and $clock.Elapsed.TotalSeconds -ge 16) { exit 23 }
    foreach ($process in $owned) { Stop-Process -Id $process.ProcessId -Force -ErrorAction SilentlyContinue }
    $attempted = $true
    Start-Sleep -Milliseconds 200
}
`

func quiesceBrowserProfiles(profilePath string, includeChildren bool) error {
	profilePath = strings.TrimSpace(profilePath)
	if profilePath == "" || runtime.GOOS != "windows" {
		return nil
	}
	absPath, err := filepath.Abs(profilePath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", browserProfileCleanupScript)
	cmd.Env = append(os.Environ(), "COMIC_PROFILE_PATH="+absPath, "COMIC_PROFILE_CHILDREN="+strconv.FormatBool(includeChildren))
	cmd.SysProcAttr = hiddenSysProcAttr()
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("release browser profile %s: %w", absPath, ctx.Err())
	}
	if err != nil {
		return fmt.Errorf("release browser profile %s: %w: %s", absPath, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func cleanupTaskBrowserProfile(taskID int, worker, purpose string) error {
	worker = strings.TrimSpace(worker)
	if worker == "" {
		return nil
	}
	path := taskBrowserProfileDir(worker, taskID, purpose)
	if path == "" {
		return nil
	}
	if err := quiesceBrowserProfile(path); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := os.RemoveAll(path); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(150 * time.Millisecond)
	}
	return lastErr
}

func cleanupTaskBrowserProfiles(taskID int, worker string) error {
	worker = strings.TrimSpace(worker)
	if worker == "" {
		return nil
	}
	root := taskBrowserProfileRoot(worker, taskID)
	if root == "" {
		return nil
	}
	// Chromium starts in a per-engine child, not at the task directory.
	if err := quiesceBrowserProfiles(root, true); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := os.RemoveAll(root); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(150 * time.Millisecond)
	}
	return lastErr
}

func pythonBinCandidates() []string {
	bundled := bundledPythonExecutable()
	candidates := []string{bundled}
	if !runningFromPortableBundle() {
		candidates = append(candidates,
			strings.TrimSpace(os.Getenv("COMIC_DOWNLOADER_PYTHON")),
			strings.TrimSpace(os.Getenv("PYTHON")),
		)
		candidates = append(candidates, condaPythonCandidates()...)
		candidates = append(candidates, "python", "py")
	}
	var bins []string
	seen := make(map[string]bool)
	for _, bin := range candidates {
		if bin == "" {
			continue
		}
		key := strings.ToLower(bin)
		if seen[key] {
			continue
		}
		seen[key] = true
		if pythonBinSupportsDrissionPage(bin) {
			bins = append(bins, bin)
		}
	}
	return bins
}

func runningFromPortableBundle() bool {
	if exe, err := os.Executable(); err == nil {
		return looksLikePortableBundle(filepath.Dir(exe))
	}
	return false
}

func pythonBinSupportsDrissionPage(bin string) bool {
	if bin == "" {
		return false
	}
	if strings.HasSuffix(strings.ToLower(bin), ".exe") || filepath.IsAbs(bin) {
		if _, err := os.Stat(bin); err != nil {
			return false
		}
	}
	cmd := exec.Command(bin, "-c", "import DrissionPage")
	cmd.SysProcAttr = hiddenSysProcAttr()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}

func hiddenSysProcAttr() *syscall.SysProcAttr {
	if runtime.GOOS != "windows" {
		return nil
	}
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000,
	}
}

func removeTaskID(ids []int, target int) []int {
	if len(ids) == 0 {
		return ids
	}
	next := ids[:0]
	for _, id := range ids {
		if id != target {
			next = append(next, id)
		}
	}
	return next
}

func condaPythonCandidates() []string {
	var candidates []string
	roots := []string{}
	for _, env := range []string{"CONDA_PREFIX", "MAMBA_ROOT_PREFIX", "CONDA_EXE"} {
		if value := strings.TrimSpace(os.Getenv(env)); value != "" {
			roots = append(roots, value)
		}
	}
	roots = append(roots, `C:\ProgramData\miniforge3`, `C:\Program Files\Miniforge3`)
	for _, root := range roots {
		base := root
		if strings.HasSuffix(strings.ToLower(base), `\python.exe`) {
			base = filepath.Dir(filepath.Dir(base))
		}
		if strings.HasSuffix(strings.ToLower(base), `\scripts\conda.exe`) || strings.HasSuffix(strings.ToLower(base), `\scripts\mamba.exe`) {
			base = filepath.Dir(filepath.Dir(base))
		}
		for _, rel := range []string{
			filepath.Join(base, "envs", "comic_downloader", "python.exe"),
			filepath.Join(base, "envs", "comic_downloader", "python3.exe"),
			filepath.Join(base, "python.exe"),
			filepath.Join(base, "python3.exe"),
		} {
			if _, err := os.Stat(rel); err == nil {
				candidates = append(candidates, rel)
			}
		}
	}
	return candidates
}

func bundledPythonExecutable() string {
	candidates := []string{
		resourcePath("runtime", "python", "python.exe"),
		resourcePath("runtime", "python", "python3.exe"),
		resourcePath("runtime", "python", "bin", "python.exe"),
		resourcePath("runtime", "python", "bin", "python3.exe"),
		resourcePath("runtime", "Python", "python.exe"),
		resourcePath("runtime", "Python", "python3.exe"),
	}
	for _, candidate := range candidates {
		if candidate != "" {
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	return ""
}

func bundledChromiumPath() string {
	candidates := []string{
		resourcePath("runtime", "chromium", "chrome.exe"),
		resourcePath("runtime", "chromium", "Chrome.exe"),
		resourcePath("runtime", "chromium", "chrome"),
	}
	for _, candidate := range candidates {
		if candidate != "" && isRegularChromiumFile(candidate) {
			return candidate
		}
	}
	return ""
}
