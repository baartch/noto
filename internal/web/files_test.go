package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"noto/internal/chat"
	"noto/internal/reference"
	"noto/internal/store"
)

type webFileItem struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type webFileList struct {
	Items []webFileItem `json:"items"`
}

type webFileResponse struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type webFileManager struct {
	mu            sync.Mutex
	files         map[string]webFileItem
	contents      map[string][]byte
	started       chan struct{}
	released      chan struct{}
	completed     chan struct{}
	canceled      chan struct{}
	cancelReady   chan struct{}
	releaseOnce   sync.Once
	cancelOnce    sync.Once
	statusAfter   string
	scanErr       error
	scanCalls     int
	cancelFirst   bool
	returnEntered chan struct{}
	returnRelease chan struct{}
	importEntered chan struct{}
	importRelease chan struct{}
}

func newWebFileManager(block bool, statusAfter string) *webFileManager {
	m := &webFileManager{
		files: make(map[string]webFileItem), contents: make(map[string][]byte),
		started: make(chan struct{}, 16), released: make(chan struct{}),
		completed: make(chan struct{}, 16), canceled: make(chan struct{}, 16), cancelReady: make(chan struct{}), statusAfter: statusAfter,
	}
	if !block {
		m.releaseScan()
	}
	return m
}

func (m *webFileManager) releaseScan()         { m.releaseOnce.Do(func() { close(m.released) }) }
func (m *webFileManager) releaseCanceledScan() { m.cancelOnce.Do(func() { close(m.cancelReady) }) }

func (m *webFileManager) holdNextScanReturn() (<-chan struct{}, func()) {
	m.mu.Lock()
	m.returnEntered = make(chan struct{})
	m.returnRelease = make(chan struct{})
	entered, release := m.returnEntered, m.returnRelease
	m.mu.Unlock()
	return entered, func() { close(release) }
}

func (m *webFileManager) holdNextImport() (<-chan struct{}, func()) {
	m.mu.Lock()
	m.importEntered = make(chan struct{})
	m.importRelease = make(chan struct{})
	entered, release := m.importEntered, m.importRelease
	m.mu.Unlock()
	return entered, func() { close(release) }
}

func (m *webFileManager) ListFiles(context.Context) ([]reference.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]reference.FileInfo, 0, len(m.files))
	for _, item := range m.files {
		items = append(items, reference.FileInfo{Path: item.Path, Status: item.Status})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return items, nil
}

func (m *webFileManager) ImportFile(_ context.Context, name string, source io.Reader, replace bool) error {
	body, err := io.ReadAll(source)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if _, exists := m.files[name]; exists && !replace {
		m.mu.Unlock()
		return reference.ErrFileExists
	}
	if !strings.HasSuffix(strings.ToLower(name), ".md") && !strings.HasSuffix(strings.ToLower(name), ".txt") && !strings.HasSuffix(strings.ToLower(name), ".pdf") {
		m.mu.Unlock()
		return reference.ErrUnsupported
	}
	m.files[name] = webFileItem{Path: name, Status: "unindexed"}
	m.contents[name] = body
	entered, release := m.importEntered, m.importRelease
	m.importEntered, m.importRelease = nil, nil
	m.mu.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	return nil
}

func (m *webFileManager) DeleteFile(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, name)
	delete(m.contents, name)
	return nil
}

func (m *webFileManager) ScanFiles(ctx context.Context) ([]reference.Diagnostic, error) {
	m.mu.Lock()
	m.scanCalls++
	if m.cancelFirst {
		m.cancelFirst = false
		m.mu.Unlock()
		m.completed <- struct{}{}
		return nil, context.Canceled
	}
	m.mu.Unlock()
	select {
	case m.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		m.canceled <- struct{}{}
		<-m.cancelReady
		m.completed <- struct{}{}
		return nil, ctx.Err()
	case <-m.released:
	}
	m.mu.Lock()
	for path, item := range m.files {
		item.Status = m.statusAfter
		if m.scanErr != nil {
			item.Status = "failed"
		}
		m.files[path] = item
	}
	err := m.scanErr
	entered, release := m.returnEntered, m.returnRelease
	m.returnEntered, m.returnRelease = nil, nil
	m.mu.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	m.completed <- struct{}{}
	return nil, err
}

type webFileSession struct {
	*testChatSession
	manager chat.ReferenceFileManager
	closed  chan struct{}
	once    sync.Once
}

func (s *webFileSession) ReferenceFiles() chat.ReferenceFileManager { return s.manager }
func (s *webFileSession) Close(context.Context)                     { s.once.Do(func() { close(s.closed) }) }

func newWebFilesHandler(t *testing.T, manager chat.ReferenceFileManager, session *webFileSession) (*Service, http.Handler, *store.Profile) {
	t.Helper()
	profile := &store.Profile{ID: "p1", Name: "Artist", Slug: "artist"}
	if session == nil {
		session = &webFileSession{testChatSession: &testChatSession{}, manager: manager, closed: make(chan struct{})}
	}
	service := NewService(nil, profile, session, "model", false)
	handler := NewHandler(service, testOrigin)
	t.Cleanup(func() {
		if files, ok := manager.(*webFileManager); ok {
			files.releaseScan()
			files.releaseCanceledScan()
		}
		_ = service.Stop(context.Background())
		_ = service.CloseRuntime(context.Background())
	})
	return service, handler, profile
}

func multipartFileRequest(t *testing.T, h http.Handler, path, profile, name, contents string, replace bool) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if profile != "" {
		if err := writer.WriteField("profile", profile); err != nil {
			t.Fatal(err)
		}
	}
	if replace {
		if err := writer.WriteField("replace", "true"); err != nil {
			t.Fatal(err)
		}
	}
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, contents); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, &body)
	request.Host = "127.0.0.1:8080"
	request.Header.Set("Origin", testOrigin)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	h.ServeHTTP(recorder, request)
	return recorder
}

func TestFileAPIListsImportsReplacesAndDeletesProfileFiles(t *testing.T) {
	manager := newWebFileManager(false, "ready")
	manager.files["nested/guide.md"] = webFileItem{Path: "nested/guide.md", Status: "ready"}
	manager.files["image.png"] = webFileItem{Path: "image.png", Status: "unsupported"}
	_, handler, _ := newWebFilesHandler(t, manager, nil)

	response := request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/files status = %d: %s", response.Code, response.Body.String())
	}
	var list webFileList
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || list.Items[0] != (webFileItem{Path: "image.png", Status: "unsupported"}) || list.Items[1] != (webFileItem{Path: "nested/guide.md", Status: "ready"}) {
		t.Fatalf("GET /api/files items = %#v", list.Items)
	}

	response = multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "first upload", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("POST /api/files status = %d: %s", response.Code, response.Body.String())
	}
	var uploaded webFileResponse
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil || uploaded.Path != "guide.md" || uploaded.Status != "indexing" {
		t.Fatalf("upload response = %+v, %v", uploaded, err)
	}
	<-manager.completed

	response = multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "duplicate", false)
	if response.Code != http.StatusConflict {
		t.Fatalf("duplicate upload status = %d, want 409: %s", response.Code, response.Body.String())
	}
	response = multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "replacement", true)
	if response.Code != http.StatusAccepted {
		t.Fatalf("replacement status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.completed
	manager.mu.Lock()
	if string(manager.contents["guide.md"]) != "replacement" {
		manager.mu.Unlock()
		t.Fatal("replacement contents were not imported")
	}
	manager.mu.Unlock()

	deleteBody := `{"profile":"artist","path":"guide.md"}`
	response = deleteJSONRequest(handler, "/api/files", deleteBody, testOrigin)
	if response.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/files status = %d: %s", response.Code, response.Body.String())
	}
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET after delete status = %d", response.Code)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil || len(list.Items) != 2 {
		t.Fatalf("files after deleting guide = %#v, %v", list.Items, err)
	}
}

func TestFileAPIRetriesFailedIndexing(t *testing.T) {
	manager := newWebFileManager(true, "ready")
	manager.files["guide.md"] = webFileItem{Path: "guide.md", Status: "failed"}
	_, handler, _ := newWebFilesHandler(t, manager, nil)

	response := request(handler, http.MethodPost, "/api/files/retry", `{"profile":"artist","path":"guide.md"}`, testOrigin)
	if response.Code != http.StatusAccepted {
		t.Fatalf("POST /api/files/retry status = %d: %s", response.Code, response.Body.String())
	}
	var retried webFileResponse
	if err := json.Unmarshal(response.Body.Bytes(), &retried); err != nil || retried != (webFileResponse{Path: "guide.md", Status: "indexing"}) {
		t.Fatalf("retry response = %+v, %v", retried, err)
	}
	select {
	case <-manager.started:
	case <-time.After(2 * time.Second):
		t.Fatal("retry scan did not start")
	}

	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	var list webFileList
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].Status != "indexing" {
		t.Fatalf("files during retry = %+v (%d %s)", list.Items, response.Code, response.Body.String())
	}
	response = request(handler, http.MethodPost, "/api/files/retry", `{"profile":"artist","path":"guide.md"}`, testOrigin)
	if response.Code != http.StatusConflict {
		t.Fatalf("retrying an indexing file status = %d, want 409: %s", response.Code, response.Body.String())
	}

	manager.releaseScan()
	<-manager.completed
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil || list.Items[0].Status != "ready" {
		t.Fatalf("files after retry = %+v (%d %s)", list.Items, response.Code, response.Body.String())
	}
	response = request(handler, http.MethodPost, "/api/files/retry", `{"profile":"artist","path":"guide.md"}`, testOrigin)
	if response.Code != http.StatusConflict {
		t.Fatalf("retrying a ready file status = %d, want 409: %s", response.Code, response.Body.String())
	}
	response = request(handler, http.MethodPost, "/api/files/retry", `{"profile":"artist","path":"missing.md"}`, testOrigin)
	if response.Code != http.StatusNotFound {
		t.Fatalf("retrying a missing file status = %d, want 404: %s", response.Code, response.Body.String())
	}
}

func TestFileAPIRetryRejectsStoppedService(t *testing.T) {
	manager := newWebFileManager(false, "ready")
	manager.files["guide.md"] = webFileItem{Path: "guide.md", Status: "failed"}
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	service.mu.Lock()
	service.stopped = true
	service.mu.Unlock()

	response := request(handler, http.MethodPost, "/api/files/retry", `{"profile":"artist","path":"guide.md"}`, testOrigin)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry on stopped service status = %d, want 503: %s", response.Code, response.Body.String())
	}
}

func TestFileAPIShowsIndexingThenReadyOrFailed(t *testing.T) {
	for _, finalStatus := range []string{"ready", "failed"} {
		t.Run(finalStatus, func(t *testing.T) {
			manager := newWebFileManager(true, finalStatus)
			_, handler, _ := newWebFilesHandler(t, manager, nil)
			response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
			if response.Code != http.StatusAccepted {
				t.Fatalf("POST /api/files status = %d: %s", response.Code, response.Body.String())
			}
			select {
			case <-manager.started:
			case <-time.After(2 * time.Second):
				t.Fatal("index scan did not start")
			}
			response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
			var list webFileList
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].Status != "indexing" {
				t.Fatalf("files during index = %#v, status=%d body=%s", list.Items, response.Code, response.Body.String())
			}
			manager.releaseScan()
			<-manager.completed
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
				if json.Unmarshal(response.Body.Bytes(), &list) == nil && len(list.Items) == 1 && list.Items[0].Status == finalStatus {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatalf("final file status was not %q: %#v", finalStatus, list.Items)
		})
	}
}

func TestFileAPIReschedulesScanCanceledByConcurrentMutation(t *testing.T) {
	manager := newWebFileManager(false, "ready")
	manager.cancelFirst = true
	_, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("POST /api/files status = %d: %s", response.Code, response.Body.String())
	}
	for i := range 2 {
		select {
		case <-manager.completed:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("scan attempts completed %d times, want 2", i)
		}
	}
	manager.mu.Lock()
	calls := manager.scanCalls
	status := manager.files["guide.md"].Status
	manager.mu.Unlock()
	if calls != 2 || status != "ready" {
		t.Fatalf("scan retries=%d status=%q, want 2 and ready", calls, status)
	}
}

func TestFileIndexRescansImportsThatArriveAsCurrentScanFinishes(t *testing.T) {
	manager := newWebFileManager(false, "ready")
	returnEntered, releaseReturn := manager.holdNextScanReturn()
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "first.md", "first", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("first upload status = %d: %s", response.Code, response.Body.String())
	}
	select {
	case <-returnEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first scan did not reach its completion boundary")
	}
	response = multipartFileRequest(t, handler, "/api/files", "artist", "second.md", "second", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("second upload status = %d: %s", response.Code, response.Body.String())
	}
	releaseReturn()
	for i := range 2 {
		select {
		case <-manager.completed:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d scan(s) completed; late import was not rescanned", i)
		}
	}
	waitForFileIndexIdle(t, service, "artist")
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	var list webFileList
	if json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 2 {
		t.Fatalf("files after completion = %#v, %s", list.Items, response.Body.String())
	}
	for _, item := range list.Items {
		if item.Status != "ready" {
			t.Fatalf("late import left unindexed: %#v", list.Items)
		}
	}
}

func TestSuccessfulRescanClearsEarlierProfileIndexFailures(t *testing.T) {
	manager := newWebFileManager(false, "failed")
	manager.scanErr = errors.New("provider details must not be shown")
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "first.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("first upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.completed
	waitForFileIndexIdle(t, service, "artist")
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	var list webFileList
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].Status != "failed" {
		t.Fatalf("first scan status = %#v; response=%s", list.Items, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "provider details") {
		t.Fatalf("scan error leaked in API response: %s", response.Body.String())
	}

	manager.mu.Lock()
	manager.scanErr = nil
	manager.statusAfter = "ready"
	manager.mu.Unlock()
	response = multipartFileRequest(t, handler, "/api/files", "artist", "second.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("second upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.completed
	waitForFileIndexIdle(t, service, "artist")
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	if json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 2 {
		t.Fatalf("files after recovery = %#v, %s", list.Items, response.Body.String())
	}
	for _, item := range list.Items {
		if item.Status != "ready" {
			t.Fatalf("successful full rescan left stale status: %#v", list.Items)
		}
	}
}

func waitForFileIndexIdle(t *testing.T, service *Service, profile string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		service.mu.Lock()
		idle := service.fileIndexJobs[profile] == nil
		service.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("file index job did not become idle")
}

func TestFileAPIRejectsInvalidProfilesUploadsAndOrigins(t *testing.T) {
	manager := newWebFileManager(false, "ready")
	_, handler, _ := newWebFilesHandler(t, manager, nil)
	for _, requestPath := range []string{"/api/files", "/api/files?profile=other"} {
		response := request(handler, http.MethodGet, requestPath, "", "")
		want := http.StatusBadRequest
		if requestPath == "/api/files?profile=other" {
			want = http.StatusConflict
		}
		if response.Code != want {
			t.Errorf("GET %s status = %d, want %d", requestPath, response.Code, want)
		}
	}
	for _, test := range []struct {
		name, fileName string
		status         int
	}{
		{name: "unsupported file", fileName: "image.png", status: http.StatusUnsupportedMediaType},
		{name: "missing file", fileName: "", status: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			_ = writer.WriteField("profile", "artist")
			if test.fileName != "" {
				part, err := writer.CreateFormFile("file", test.fileName)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(part, "source")
			}
			_ = writer.Close()
			response := multipartRequest(handler, "/api/files", &body, writer.FormDataContentType(), testOrigin, "127.0.0.1:8080")
			if response.Code != test.status {
				t.Fatalf("upload status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
	if response := multipartFileRequest(t, handler, "/api/files", "other", "guide.md", "source", false); response.Code != http.StatusConflict {
		t.Fatalf("stale profile upload status = %d, want 409", response.Code)
	}
	if response := multipartRequest(handler, "/api/files", bytes.NewBufferString("bad"), "text/plain", testOrigin, "127.0.0.1:8080"); response.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("invalid content type status = %d, want 415", response.Code)
	}
	if response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false); response.Code != http.StatusAccepted {
		t.Fatalf("valid upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.completed
	var large bytes.Buffer
	writer := multipart.NewWriter(&large)
	_ = writer.WriteField("profile", "artist")
	part, err := writer.CreateFormFile("file", "large.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(part, strings.NewReader(strings.Repeat("x", reference.MaxFileBytes+1)))
	_ = writer.Close()
	if response := multipartRequest(handler, "/api/files", &large, writer.FormDataContentType(), testOrigin, "127.0.0.1:8080"); response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d, want 413", response.Code)
	}
	if response := multipartRequest(handler, "/api/files", bytes.NewBuffer(nil), "multipart/form-data; boundary=invalid", "http://evil.example", "127.0.0.1:8080"); response.Code != http.StatusForbidden {
		t.Fatalf("foreign origin status = %d, want 403", response.Code)
	}
	if response := multipartRequest(handler, "/api/files", bytes.NewBuffer(nil), "multipart/form-data; boundary=invalid", testOrigin, "attacker.invalid"); response.Code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign host status = %d, want 421", response.Code)
	}
}

func TestFileAPIUnavailableAndRejectsMultipleFiles(t *testing.T) {
	_, unavailable, _ := newWebFilesHandler(t, nil, &webFileSession{testChatSession: &testChatSession{}, closed: make(chan struct{})})
	if response := request(unavailable, http.MethodGet, "/api/files?profile=artist", "", ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable GET status = %d, want 503", response.Code)
	}

	manager := newWebFileManager(false, "ready")
	_, handler, _ := newWebFilesHandler(t, manager, nil)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("profile", "artist")
	for _, filename := range []string{"one.md", "two.md"} {
		part, err := writer.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, "source")
	}
	_ = writer.Close()
	if response := multipartRequest(handler, "/api/files", &body, writer.FormDataContentType(), testOrigin, "127.0.0.1:8080"); response.Code != http.StatusBadRequest {
		t.Fatalf("multiple-file upload status = %d, want 400", response.Code)
	}
}

func multipartRequest(h http.Handler, path string, body io.Reader, contentType, origin, host string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, body)
	request.Host = host
	request.Header.Set("Content-Type", contentType)
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	h.ServeHTTP(recorder, request)
	return recorder
}

func deleteJSONRequest(h http.Handler, path, body, origin string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodDelete, path, strings.NewReader(body))
	request.Host = "127.0.0.1:8080"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	h.ServeHTTP(recorder, request)
	return recorder
}

func TestFileIndexKeepsRuntimeLeaseDuringShutdownAndProfileSwitch(t *testing.T) {
	for _, action := range []string{"shutdown", "switch"} {
		t.Run(action, func(t *testing.T) {
			manager := newWebFileManager(true, "ready")
			session := &webFileSession{testChatSession: &testChatSession{}, manager: manager, closed: make(chan struct{})}
			service, handler, _ := newWebFilesHandler(t, manager, session)
			response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
			if response.Code != http.StatusAccepted {
				t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
			}
			select {
			case <-manager.started:
			case <-time.After(2 * time.Second):
				t.Fatal("index scan did not start")
			}
			operationDone := make(chan error, 1)
			if action == "shutdown" {
				go func() { operationDone <- service.CloseRuntime(context.Background()) }()
			} else {
				backend := &testSettingsBackend{nextSession: &testChatSession{}}
				go func() {
					_, err := service.SaveSettings(context.Background(), backend, "second", "model", 1)
					operationDone <- err
				}()
			}
			select {
			case <-manager.canceled:
			case <-time.After(2 * time.Second):
				t.Fatal("runtime lifecycle did not cancel the indexing scan")
			}
			select {
			case err := <-operationDone:
				t.Fatalf("runtime retired before the indexing worker released its lease: %v", err)
			default:
			}
			manager.releaseCanceledScan()
			select {
			case err := <-operationDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("runtime did not retire after scan cancellation")
			}
			select {
			case <-session.closed:
			case <-time.After(time.Second):
				t.Fatal("old session was not closed")
			}
		})
	}
}

func TestProfileSwitchDoesNotStartAFileJobAfterPausingOldRuntime(t *testing.T) {
	manager := newWebFileManager(true, "ready")
	session := &webFileSession{testChatSession: &testChatSession{}, manager: manager, closed: make(chan struct{})}
	service, handler, _ := newWebFilesHandler(t, manager, session)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "first.md", "first", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("first upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.started

	importEntered, releaseImport := manager.holdNextImport()
	uploadDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		uploadDone <- multipartFileRequest(t, handler, "/api/files", "artist", "late.md", "late", false)
	}()
	select {
	case <-importEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("second import did not enter its runtime lease")
	}

	backend := &testSettingsBackend{nextSession: &testChatSession{}, saveStarted: make(chan struct{}, 1), releaseSave: make(chan struct{})}
	switchDone := make(chan error, 1)
	go func() {
		_, err := service.SaveSettings(context.Background(), backend, "second", "model", 1)
		switchDone <- err
	}()
	<-backend.saveStarted
	close(backend.releaseSave)
	select {
	case <-manager.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("settings transition did not cancel the active scan")
	}
	manager.releaseCanceledScan()
	<-manager.completed
	releaseImport()
	if response := <-uploadDone; response.Code != http.StatusAccepted {
		t.Fatalf("late upload status = %d: %s", response.Code, response.Body.String())
	}
	select {
	case err := <-switchDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-manager.started:
		t.Fatal("a new scan started on the old runtime after the transition paused jobs")
	case <-time.After(2 * time.Second):
		t.Fatal("profile switch remained blocked by a late indexing job")
	}
}

func TestFailedSettingsCommitResumesCanceledFileIndexJob(t *testing.T) {
	manager := newWebFileManager(true, "ready")
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.started
	commitErr := errors.New("commit failed")
	saver := &fileTransitionSaver{nextSession: &testChatSession{}, commitErr: commitErr}
	switchDone := make(chan error, 1)
	go func() {
		_, err := service.SaveSettings(context.Background(), saver, "second", "model", 1)
		switchDone <- err
	}()
	select {
	case <-manager.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("settings save did not cancel the active index job")
	}
	manager.releaseCanceledScan()
	<-manager.completed
	if err := <-switchDone; !errors.Is(err, commitErr) {
		t.Fatalf("SaveSettings() error = %v, want %v", err, commitErr)
	}
	select {
	case <-manager.started:
	case <-time.After(2 * time.Second):
		t.Fatal("failed settings save did not resume file indexing")
	}
	manager.releaseScan()
	<-manager.completed
	waitForFileIndexIdle(t, service, "artist")
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	var list webFileList
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].Status != "ready" {
		t.Fatalf("file after failed settings save = %#v, response=%s", list.Items, response.Body.String())
	}
}

func TestSameProfileSettingsSaveResumesCanceledFileIndexJob(t *testing.T) {
	manager := newWebFileManager(true, "ready")
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.started
	nextSession := &webFileSession{testChatSession: &testChatSession{}, manager: manager, closed: make(chan struct{})}
	saver := &fileTransitionSaver{nextSession: nextSession}
	switchDone := make(chan error, 1)
	go func() {
		_, err := service.SaveSettings(context.Background(), saver, "artist", "next-model", 1)
		switchDone <- err
	}()
	select {
	case <-manager.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("same-profile settings save did not pause indexing")
	}
	manager.releaseCanceledScan()
	<-manager.completed
	if err := <-switchDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-manager.started:
	case <-time.After(2 * time.Second):
		t.Fatal("same-profile settings save did not resume indexing on the new runtime")
	}
	manager.releaseScan()
	<-manager.completed
	waitForFileIndexIdle(t, service, "artist")
	response = request(handler, http.MethodGet, "/api/files?profile=artist", "", "")
	var list webFileList
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].Status != "ready" {
		t.Fatalf("file after model save = %#v, response=%s", list.Items, response.Body.String())
	}
}

func TestRecoveryRequiredSettingsFailureDoesNotRestartFileIndexing(t *testing.T) {
	manager := newWebFileManager(true, "ready")
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.started
	saver := &fileTransitionSaver{nextSession: &testChatSession{}, commitErr: ErrSettingsRecoveryRequired}
	switchDone := make(chan error, 1)
	go func() {
		_, err := service.SaveSettings(context.Background(), saver, "second", "model", 1)
		switchDone <- err
	}()
	select {
	case <-manager.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("settings recovery failure did not pause the index job")
	}
	manager.releaseCanceledScan()
	<-manager.completed
	if err := <-switchDone; !errors.Is(err, ErrSettingsRecoveryRequired) {
		t.Fatalf("SaveSettings() error = %v, want recovery required", err)
	}
	select {
	case <-manager.started:
		t.Fatal("index worker restarted against a recovery-required runtime")
	case <-time.After(100 * time.Millisecond):
	}
	if response := request(handler, http.MethodGet, "/api/files?profile=artist", "", ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET during recovery required status = %d, want 503", response.Code)
	}
}

func TestRecoveryRequiredDuringPrepareCancelsActiveFileIndexing(t *testing.T) {
	manager := newWebFileManager(true, "ready")
	service, handler, _ := newWebFilesHandler(t, manager, nil)
	response := multipartFileRequest(t, handler, "/api/files", "artist", "guide.md", "source", false)
	if response.Code != http.StatusAccepted {
		t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
	}
	<-manager.started
	saver := &fileTransitionSaver{prepareErr: ErrSettingsRecoveryRequired}
	_, err := service.SaveSettings(context.Background(), saver, "second", "model", 1)
	if !errors.Is(err, ErrSettingsRecoveryRequired) {
		t.Fatalf("SaveSettings() error = %v, want recovery required", err)
	}
	select {
	case <-manager.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery-required Prepare failure left the index worker running")
	}
	manager.releaseCanceledScan()
	<-manager.completed
	if response := request(handler, http.MethodGet, "/api/files?profile=artist", "", ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET during recovery required status = %d, want 503", response.Code)
	}
}

type fileTransitionSaver struct {
	nextSession ChatSession
	commitErr   error
	prepareErr  error
}

func (s *fileTransitionSaver) Prepare(_ context.Context, _ ProfileRuntime, slug, model string) (PreparedSettings, error) {
	if s.prepareErr != nil {
		return nil, s.prepareErr
	}
	return &fileTransitionPrepared{runtime: NewProfileRuntime(nil, &store.Profile{ID: slug, Name: slug, Slug: slug}, s.nextSession, model, false), err: s.commitErr}, nil
}

type fileTransitionPrepared struct {
	runtime ProfileRuntime
	err     error
}

func (p *fileTransitionPrepared) Commit(context.Context) (ProfileRuntime, error) {
	return p.runtime, p.err
}
func (*fileTransitionPrepared) Abort() {}

var _ chat.ReferenceFileManager = (*webFileManager)(nil)
