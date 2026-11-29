package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"noto/internal/chat"
	"noto/internal/reference"
)

const maxFileRequestBytes = reference.MaxFileBytes + 64*1024

var (
	// ErrFilesUnavailable indicates the active runtime cannot manage profile files.
	ErrFilesUnavailable = errors.New("web: profile files unavailable")
	// ErrFilesProfileConflict indicates the request used a profile other than the active one.
	ErrFilesProfileConflict = errors.New("web: profile files request is stale")
	// ErrFileNotFound indicates a retry referenced a file outside the active profile.
	ErrFileNotFound = errors.New("web: profile file not found")
	// ErrFileNotFailed indicates a retry referenced a file that is not currently failed.
	ErrFileNotFailed = errors.New("web: profile file is not failed")
)

type fileIndexJob struct {
	id         uint64
	generation uint64
	cancel     context.CancelFunc
	paths      map[string]struct{}
}

type referenceFilesSession interface {
	ReferenceFiles() chat.ReferenceFileManager
}

// ProfileFiles lists the requested active profile's files and indexing status.
func (s *Service) ProfileFiles(ctx context.Context, profileSlug string) (ProfileFilesDTO, error) {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	manager, err := s.profileFileManager(profileSlug)
	if err != nil {
		return ProfileFilesDTO{}, err
	}
	items, err := manager.ListFiles(ctx)
	if err != nil {
		return ProfileFilesDTO{}, err
	}
	indexing, failed := s.fileIndexStatuses(profileSlug)
	result := ProfileFilesDTO{Items: make([]ProfileFileDTO, 0, len(items))}
	for _, item := range items {
		status := item.Status
		if _, ok := failed[item.Path]; ok {
			status = "failed"
		}
		if _, ok := indexing[item.Path]; ok {
			status = "indexing"
		}
		result.Items = append(result.Items, ProfileFileDTO{Path: item.Path, Status: status})
	}
	return result, nil
}

// ImportProfileFile imports one source and transfers its runtime read lease to the index worker.
func (s *Service) ImportProfileFile(ctx context.Context, profileSlug, filePath string, source io.Reader, replace bool) (ProfileFileDTO, error) {
	s.runtimeMu.RLock()
	keepLease := false
	defer func() {
		if !keepLease {
			s.runtimeMu.RUnlock()
		}
	}()
	manager, err := s.profileFileManager(profileSlug)
	if err != nil {
		return ProfileFileDTO{}, err
	}
	if err := manager.ImportFile(ctx, filePath, source, replace); err != nil {
		return ProfileFileDTO{}, err
	}
	keepLease, err = s.startFileIndexing(profileSlug, filePath, manager)
	if err != nil {
		return ProfileFileDTO{}, err
	}
	return ProfileFileDTO{Path: filePath, Status: "indexing"}, nil
}

// RetryProfileFileIndexing starts a new indexing scan for an existing failed file.
func (s *Service) RetryProfileFileIndexing(ctx context.Context, profileSlug, filePath string) (ProfileFileDTO, error) {
	s.runtimeMu.RLock()
	keepLease := false
	defer func() {
		if !keepLease {
			s.runtimeMu.RUnlock()
		}
	}()
	manager, err := s.profileFileManager(profileSlug)
	if err != nil {
		return ProfileFileDTO{}, err
	}
	s.fileOpsMu.Lock()
	defer s.fileOpsMu.Unlock()
	items, err := manager.ListFiles(ctx)
	if err != nil {
		return ProfileFileDTO{}, err
	}
	indexing, failed := s.fileIndexStatuses(profileSlug)
	found := false
	failedFile := false
	for _, item := range items {
		if item.Path != filePath {
			continue
		}
		found = true
		failedFile = item.Status == "failed"
		break
	}
	if !found {
		return ProfileFileDTO{}, ErrFileNotFound
	}
	if _, ok := failed[filePath]; ok {
		failedFile = true
	}
	if _, ok := indexing[filePath]; ok || !failedFile {
		return ProfileFileDTO{}, ErrFileNotFailed
	}
	keepLease, err = s.startFileIndexing(profileSlug, filePath, manager)
	if err != nil {
		return ProfileFileDTO{}, err
	}
	return ProfileFileDTO{Path: filePath, Status: "indexing"}, nil
}

// DeleteProfileFile removes one source file from the requested active profile.
func (s *Service) DeleteProfileFile(ctx context.Context, profileSlug, filePath string) error {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	manager, err := s.profileFileManager(profileSlug)
	if err != nil {
		return err
	}
	s.fileOpsMu.Lock()
	defer s.fileOpsMu.Unlock()
	if err := manager.DeleteFile(ctx, filePath); err != nil {
		return err
	}
	s.removeFileIndexPath(profileSlug, filePath)
	return nil
}

func (s *Service) profileFileManager(profileSlug string) (chat.ReferenceFileManager, error) {
	s.mu.Lock()
	recoveryRequired := s.recoveryRequired
	s.mu.Unlock()
	if recoveryRequired {
		return nil, ErrSettingsRecoveryRequired
	}
	runtime := s.runtime
	if runtime == nil || runtime.Profile == nil {
		return nil, ErrFilesUnavailable
	}
	if profileSlug == "" || runtime.Profile.Slug != profileSlug {
		return nil, ErrFilesProfileConflict
	}
	session, ok := runtime.Session.(referenceFilesSession)
	if !ok || session.ReferenceFiles() == nil {
		return nil, ErrFilesUnavailable
	}
	return session.ReferenceFiles(), nil
}

func (s *Service) startFileIndexing(profileSlug, filePath string, manager chat.ReferenceFileManager) (bool, error) {
	s.mu.Lock()
	if s.stopped || s.recoveryRequired {
		stopped, recoveryRequired := s.stopped, s.recoveryRequired
		s.mu.Unlock()
		if stopped {
			return false, ErrServiceStopped
		}
		if recoveryRequired {
			return false, ErrSettingsRecoveryRequired
		}
		return false, ErrFilesUnavailable
	}
	if s.switching {
		if s.fileIndexPending[profileSlug] == nil {
			s.fileIndexPending[profileSlug] = make(map[string]struct{})
		}
		s.fileIndexPending[profileSlug][filePath] = struct{}{}
		delete(s.fileIndexFailure[profileSlug], filePath)
		s.mu.Unlock()
		return false, nil
	}
	if job := s.fileIndexJobs[profileSlug]; job != nil {
		job.paths[filePath] = struct{}{}
		job.generation++
		delete(s.fileIndexFailure[profileSlug], filePath)
		s.mu.Unlock()
		return false, nil
	}
	ctx, cancel := context.WithCancel(s.serviceCtx)
	s.nextFileIndexID++
	job := &fileIndexJob{id: s.nextFileIndexID, generation: 1, cancel: cancel, paths: map[string]struct{}{filePath: {}}}
	s.fileIndexJobs[profileSlug] = job
	delete(s.fileIndexFailure[profileSlug], filePath)
	s.mu.Unlock()

	go func() {
		var scanErr error
		for {
			s.mu.Lock()
			if s.fileIndexJobs[profileSlug] != job {
				s.mu.Unlock()
				break
			}
			generation := job.generation
			s.mu.Unlock()

			_, scanErr = manager.ScanFiles(ctx)
			s.mu.Lock()
			if s.fileIndexJobs[profileSlug] != job {
				s.mu.Unlock()
				break
			}
			if job.generation != generation || (errors.Is(scanErr, context.Canceled) && ctx.Err() == nil) {
				s.mu.Unlock()
				continue
			}
			delete(s.fileIndexJobs, profileSlug)
			switch {
			case scanErr == nil:
				delete(s.fileIndexFailure, profileSlug)
			case !errors.Is(scanErr, context.Canceled):
				if s.fileIndexFailure[profileSlug] == nil {
					s.fileIndexFailure[profileSlug] = make(map[string]struct{})
				}
				for path := range job.paths {
					s.fileIndexFailure[profileSlug][path] = struct{}{}
				}
			default:
				for path := range job.paths {
					delete(s.fileIndexFailure[profileSlug], path)
				}
			}
			s.mu.Unlock()
			break
		}
		cancel()
		s.runtimeMu.RUnlock()
	}()
	return true, nil
}

func (s *Service) fileIndexStatuses(profileSlug string) (map[string]struct{}, map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	indexing := make(map[string]struct{})
	if job := s.fileIndexJobs[profileSlug]; job != nil {
		for path := range job.paths {
			indexing[path] = struct{}{}
		}
	}
	for path := range s.fileIndexPending[profileSlug] {
		indexing[path] = struct{}{}
	}
	failed := make(map[string]struct{}, len(s.fileIndexFailure[profileSlug]))
	for path := range s.fileIndexFailure[profileSlug] {
		failed[path] = struct{}{}
	}
	return indexing, failed
}

func (s *Service) removeFileIndexPath(profileSlug, filePath string) {
	s.mu.Lock()
	if job := s.fileIndexJobs[profileSlug]; job != nil {
		delete(job.paths, filePath)
	}
	delete(s.fileIndexPending[profileSlug], filePath)
	delete(s.fileIndexFailure[profileSlug], filePath)
	s.mu.Unlock()
}

func (s *Service) pauseFileIndexJobs() {
	s.mu.Lock()
	jobs := s.fileIndexJobs
	s.fileIndexJobs = make(map[string]*fileIndexJob)
	for profileSlug, job := range jobs {
		if s.fileIndexPending[profileSlug] == nil {
			s.fileIndexPending[profileSlug] = make(map[string]struct{})
		}
		for path := range job.paths {
			s.fileIndexPending[profileSlug][path] = struct{}{}
		}
	}
	s.mu.Unlock()
	for _, job := range jobs {
		job.cancel()
	}
}

func (s *Service) cancelFileIndexJobs() {
	s.mu.Lock()
	jobs := s.fileIndexJobs
	s.fileIndexJobs = make(map[string]*fileIndexJob)
	s.fileIndexFailure = make(map[string]map[string]struct{})
	s.fileIndexPending = make(map[string]map[string]struct{})
	s.mu.Unlock()
	for _, job := range jobs {
		job.cancel()
	}
}

func (s *Service) takeFileIndexPendingLocked() map[string]map[string]struct{} {
	pending := s.fileIndexPending
	s.fileIndexPending = make(map[string]map[string]struct{})
	return pending
}

func (s *Service) resumeFileIndexPaths(pending map[string]map[string]struct{}) {
	if len(pending) == 0 {
		return
	}
	s.runtimeMu.RLock()
	runtime := s.runtime
	if runtime == nil || runtime.Profile == nil {
		s.runtimeMu.RUnlock()
		return
	}
	paths := pending[runtime.Profile.Slug]
	if len(paths) == 0 {
		s.runtimeMu.RUnlock()
		return
	}
	session, ok := runtime.Session.(referenceFilesSession)
	if !ok {
		s.runtimeMu.RUnlock()
		return
	}
	manager := session.ReferenceFiles()
	if manager == nil {
		s.runtimeMu.RUnlock()
		return
	}
	started := false
	for path := range paths {
		leaseHeld, err := s.startFileIndexing(runtime.Profile.Slug, path, manager)
		started = leaseHeld || started
		if err != nil {
			continue
		}
	}
	if !started {
		s.runtimeMu.RUnlock()
	}
}

func handleFilesGet(w http.ResponseWriter, r *http.Request, service *Service) {
	profiles, ok := r.URL.Query()["profile"]
	if !ok || len(profiles) != 1 || strings.TrimSpace(profiles[0]) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_profile", "profile is required")
		return
	}
	files, err := service.ProfileFiles(r.Context(), profiles[0])
	if err != nil {
		writeFilesAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, files)
}

func handleFilesPost(w http.ResponseWriter, r *http.Request, service *Service) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "multipart_required", "request must be multipart form data")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFileRequestBytes)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "file_too_large", "uploaded file exceeds the size limit")
		} else {
			writeAPIError(w, http.StatusBadRequest, "invalid_multipart", "multipart upload is invalid")
		}
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	form := r.MultipartForm
	if form == nil || len(form.File) != 1 || len(form.File["file"]) != 1 {
		writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "exactly one file is required")
		return
	}
	for field := range form.Value {
		if field != "profile" && field != "replace" {
			writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "only profile, replace, and one file are accepted")
			return
		}
	}
	profileValues := form.Value["profile"]
	if len(profileValues) != 1 || strings.TrimSpace(profileValues[0]) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_profile", "profile is required")
		return
	}
	replace := false
	if values, exists := form.Value["replace"]; exists {
		if len(values) != 1 {
			writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "replace must be a single boolean value")
			return
		}
		replace, err = strconv.ParseBool(values[0])
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "replace must be true or false")
			return
		}
	}
	for field := range form.File {
		if field != "file" {
			writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "only one file field is accepted")
			return
		}
	}
	fileHeader := form.File["file"][0]
	if fileHeader.Size > reference.MaxFileBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "file_too_large", "uploaded file exceeds the size limit")
		return
	}
	name := filepath.Base(fileHeader.Filename)
	if name == "." || name == string(filepath.Separator) || name == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "file name is required")
		return
	}
	file, err := fileHeader.Open()
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_file_upload", "uploaded file could not be read")
		return
	}
	defer func() { _ = file.Close() }()
	result, err := service.ImportProfileFile(r.Context(), profileValues[0], name, file, replace)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeFilesAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func handleFileRetry(w http.ResponseWriter, r *http.Request, service *Service) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "json_required", "request content type must be application/json")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var body struct {
		Profile string `json:"profile"`
		Path    string `json:"path"`
	}
	if err := decoder.Decode(&body); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "body_too_large", "file request exceeds 64 KiB")
		} else {
			writeAPIError(w, http.StatusBadRequest, "invalid_json", "file request is invalid")
		}
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "file request must contain one JSON object")
		return
	}
	if strings.TrimSpace(body.Profile) == "" || strings.TrimSpace(body.Path) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_file_request", "profile and path are required")
		return
	}
	result, err := service.RetryProfileFileIndexing(r.Context(), body.Profile, body.Path)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeFilesAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func handleFilesDelete(w http.ResponseWriter, r *http.Request, service *Service) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "json_required", "request content type must be application/json")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var body struct {
		Profile string `json:"profile"`
		Path    string `json:"path"`
	}
	if err := decoder.Decode(&body); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "body_too_large", "file request exceeds 64 KiB")
		} else {
			writeAPIError(w, http.StatusBadRequest, "invalid_json", "file request is invalid")
		}
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "file request must contain one JSON object")
		return
	}
	if strings.TrimSpace(body.Profile) == "" || strings.TrimSpace(body.Path) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_file_request", "profile and path are required")
		return
	}
	if err := service.DeleteProfileFile(r.Context(), body.Profile, body.Path); err != nil {
		writeFilesAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeFilesAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrFilesUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "files_unavailable", "profile files are unavailable")
	case errors.Is(err, ErrFilesProfileConflict):
		writeAPIError(w, http.StatusConflict, "profile_conflict", "active profile changed; refresh files")
	case errors.Is(err, ErrFileNotFound):
		writeAPIError(w, http.StatusNotFound, "file_not_found", "file was not found in the active profile")
	case errors.Is(err, ErrFileNotFailed):
		writeAPIError(w, http.StatusConflict, "file_not_failed", "file is not currently failed")
	case errors.Is(err, ErrSettingsRecoveryRequired):
		writeAPIError(w, http.StatusServiceUnavailable, "settings_recovery_required", "settings require recovery; file operations are unavailable")
	case errors.Is(err, reference.ErrFileExists):
		writeAPIError(w, http.StatusConflict, "file_exists", "a file with this name already exists")
	case errors.Is(err, reference.ErrUnsupported):
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_file", "only TXT, Markdown, and PDF files are supported")
	case errors.Is(err, reference.ErrTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "file_too_large", "uploaded file exceeds the size limit")
	case errors.Is(err, reference.ErrUnsafePath):
		writeAPIError(w, http.StatusBadRequest, "invalid_file_path", "file name is invalid")
	case errors.Is(err, ErrServiceStopped):
		writeAPIError(w, http.StatusServiceUnavailable, "files_unavailable", "profile files are unavailable")
	default:
		writeAPIError(w, http.StatusInternalServerError, "file_operation_failed", "file operation failed")
	}
}
