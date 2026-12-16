package httpapi

import (
	"context"
	"errors"
	"github.com/chironjit/serversend/shared/vault"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chironjit/serversend/apps/server/internal/auth"
	"github.com/chironjit/serversend/apps/server/internal/uploads"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
)

// WithTransfers enables device sessions and the standard upload, catalog and
// download routes. It requires WithAuthentication: every route below resolves
// its caller from an access token on each request.
func WithTransfers(service *uploads.Service) Option {
	return func(o *options) { o.transfers = service }
}

// WithRequestTimeout matches the stall bound of file bodies to the server's
// request deadline. The default is 30 seconds.
func WithRequestTimeout(timeout time.Duration) Option {
	return func(o *options) { o.timeout = timeout }
}

// bodyProgress replaces the server's fixed request deadline for a file body:
// the request may run for as long as bytes keep moving, and is cut off once
// none have moved for the idle time. Each direction has a single user.
type bodyProgress struct {
	r          *http.Request
	controller *http.ResponseController
	idle       time.Duration
	last       time.Time
}

func (p *bodyProgress) moved(n int) {
	// A revoked session's request (see monitorSession) stays cut off.
	if now := time.Now(); n > 0 && now.Sub(p.last) >= p.idle/4 && p.r.Context().Err() == nil {
		p.last = now
		_ = p.controller.SetReadDeadline(now.Add(p.idle))
		_ = p.controller.SetWriteDeadline(now.Add(p.idle))
	}
}

type progressReader struct {
	io.ReadCloser
	*bodyProgress
}

func (r progressReader) Read(b []byte) (int, error) {
	n, err := r.ReadCloser.Read(b)
	r.moved(n)
	return n, err
}

type progressWriter struct {
	io.Writer
	*bodyProgress
}

func (w progressWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	w.moved(n)
	return n, err
}

func (t *transferRoutes) progress(w http.ResponseWriter, r *http.Request) *bodyProgress {
	return &bodyProgress{r: r, controller: http.NewResponseController(w), idle: t.idle}
}

const (
	sessionsPath       = api.BasePath + "/sessions"
	currentSessionPath = api.BasePath + "/sessions/current"
)

func bearer(r *http.Request) string {
	parts := strings.Split(r.Header.Get("Authorization"), " ")
	if len(parts) != 2 || parts[0] != "Bearer" {
		if r.Header.Get("Authorization") == "" {
			if cookie, err := r.Cookie("__Host-serversend-admin"); err == nil {
				return cookie.Value
			}
		}
		return ""
	}
	return parts[1]
}

// writeFailure sends typed API errors as they are and hides everything else
// behind a generic message; the detail goes to the operator's log only.
func writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	var typed api.Error
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &typed):
		logResponseError(r, typed.Code.HTTPStatus(), typed.Message)
		writeJSON(w, r, typed.Code.HTTPStatus(), api.ErrorResponse{Error: typed})
	case errors.As(err, &tooLarge):
		writeError(w, r, 413, api.RequestTooLarge, "Request body exceeds the server's advertised limit")
	case r.Context().Err() != nil:
		writeError(w, r, 503, api.Unavailable, "Request was interrupted; try again")
	case errors.Is(err, syscall.ENOSPC) || strings.Contains(err.Error(), "database or disk is full"):
		logFailure(r, err)
		writeError(w, r, api.CapacityExhausted.HTTPStatus(), api.CapacityExhausted, "The server's storage is full; free space on the server and try again")
	default:
		// Storage and database failures here are usually momentary (a busy
		// database, a slow or briefly failing disk), and clients give up for
		// good on anything they are not told to retry.
		logFailure(r, err)
		w.Header().Set("Retry-After", strconv.Itoa(failureRetrySeconds))
		writeJSON(w, r, 503, api.ErrorResponse{Error: api.Error{Code: api.Unavailable, Message: "The server could not complete this request; it can be tried again", RetryAfterSeconds: failureRetrySeconds}})
	}
}

const failureRetrySeconds = 5

// serveSessions turns a verified second factor into a device session, and
// ends one. Sign-in uses the restricted challenge, never an existing session.
func serveSessions(w http.ResponseWriter, r *http.Request, accounts *auth.Service) bool {
	if r.URL.Path == currentSessionPath && r.Method != http.MethodGet {
		if origin := r.Header.Get("Origin"); origin != "" && origin != "https://"+r.Host || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeError(w, r, 403, api.PermissionDenied, "Use the server's own secure origin")
			return true
		}
	}
	switch {
	case r.URL.Path == currentSessionPath && r.Method == http.MethodGet:
		session, err := accounts.Authorize(r.Context(), bearer(r))
		if err != nil {
			writeAuthenticationError(w, r, err)
		} else {
			csrf := ""
			if cookie, err := r.Cookie(adminCookie); err == nil && r.Header.Get("Authorization") == "" {
				csrf = csrfToken(cookie.Value)
			}
			writeJSON(w, r, 200, api.Session{CSRFToken: csrf, AccountID: session.AccountID, ServerID: accounts.ServerID(), Role: session.Role, Username: session.Username, DeviceID: session.DeviceID})
		}
	case r.URL.Path == sessionsPath && r.Method == http.MethodPost:
		contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || contentType != "application/json" || r.Header.Get("Content-Encoding") != "" {
			writeError(w, r, 415, api.InvalidRequest, "Send an uncompressed application/json request")
			return true
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "https://"+r.Host || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeError(w, r, 403, api.PermissionDenied, "Use the server's own secure origin for this request")
			return true
		}
		r.Body = http.MaxBytesReader(w, r.Body, api.MaxAuthenticationBytes)
		request, err := api.DecodeSessionRequest(r.Body)
		if err != nil {
			writeAuthenticationDecodeError(w, r, err)
			return true
		}
		session, err := accounts.CreateSession(r.Context(), bearer(r), request.Code, request.DeviceName, request)
		if err != nil {
			writeAuthenticationError(w, r, err)
			return true
		}
		if session.Role == "admin" && r.Header.Get("Origin") == "https://"+r.Host {
			http.SetCookie(w, &http.Cookie{Name: "__Host-serversend-admin", Value: session.AccessToken, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: session.ExpiresAt, MaxAge: int(time.Until(session.ExpiresAt).Seconds())})
			session.CSRFToken = csrfToken(session.AccessToken)
			session.AccessToken = ""
		}
		writeJSON(w, r, 201, session)
	case r.URL.Path == currentSessionPath && r.Method == http.MethodDelete:
		if err := accounts.EndSession(r.Context(), bearer(r)); err != nil {
			writeFailure(w, r, err)
			return true
		}
		http.SetCookie(w, &http.Cookie{Name: "__Host-serversend-admin", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == sessionsPath || r.URL.Path == currentSessionPath:
		w.Header().Set("Allow", map[string]string{sessionsPath: "POST", currentSessionPath: "DELETE"}[r.URL.Path])
		writeError(w, r, 405, api.InvalidRequest, "Method not allowed for this endpoint")
	default:
		return false
	}
	return true
}

type transferRoutes struct {
	accounts *auth.Service
	service  *uploads.Service
	mux      *http.ServeMux
	idle     time.Duration
}

type accountHandler func(w http.ResponseWriter, r *http.Request, account protocol.ID) error

func newTransferRoutes(accounts *auth.Service, service *uploads.Service, idle time.Duration) *transferRoutes {
	if idle <= 0 {
		idle = 30 * time.Second
	}
	t := &transferRoutes{accounts: accounts, service: service, mux: http.NewServeMux(), idle: idle}
	for pattern, handler := range map[string]accountHandler{
		"GET " + api.BasePath + "/vault":                                          t.vault,
		"PUT " + api.BasePath + "/vault":                                          t.vault,
		"GET " + api.BasePath + "/catalog/target":                                 t.uploadTarget,
		"GET " + api.BasePath + "/trash":                                          t.trash,
		"POST " + api.BasePath + "/trash/{entry}/restore":                         t.restoreTrash,
		"DELETE " + api.BasePath + "/trash/{entry}":                               t.purgeTrash,
		"GET " + api.BasePath + "/files/{file}/versions":                          t.history,
		"POST " + api.BasePath + "/files/{file}/versions/{version}/restore":       t.selectVersion,
		"POST " + api.BasePath + "/uploads":                                       t.create,
		"POST " + api.BasePath + api.BatchUploadPath:                              t.batch,
		"DELETE " + api.BasePath + "/uploads/{upload}":                            t.cancel,
		"GET " + api.BasePath + "/uploads/{upload}":                               t.get,
		"GET " + api.BasePath + "/uploads/{upload}/missing":                       t.missing,
		"PUT " + api.BasePath + "/uploads/{upload}/chunks/{index}":                t.putChunk,
		"POST " + api.BasePath + "/uploads/{upload}/finalize":                     t.finalize,
		"DELETE " + api.BasePath + "/catalog/{entry}":                             t.deleteEntry,
		"POST " + api.BasePath + "/directories":                                   t.directory,
		"GET " + api.BasePath + "/catalog/changes":                                t.catalogChanges,
		"GET " + api.BasePath + "/catalog":                                        t.catalog,
		"GET " + api.BasePath + "/files/{file}/versions/{version}/manifest":       t.manifest,
		"GET " + api.BasePath + "/files/{file}/versions/{version}/chunks/{index}": t.chunk,
	} {
		t.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// Authorization is resolved per request from live account state.
			session, err := accounts.Authorize(r.Context(), bearer(r))
			if errors.Is(err, auth.ErrCredentials) {
				writeError(w, r, 401, api.AuthenticationRequired, "Sign in again to continue")
				return
			}
			if err == nil && session.Role != "user" {
				err = api.Error{Code: api.PermissionDenied, Message: "Administrators manage accounts in /admin/; sign in with a user account to transfer files"}
			}
			if err == nil {
				stop := monitorSession(w, r, accounts, bearer(r))
				defer stop()
				err = handler(w, r, session.AccountID)
			}
			if err != nil {
				writeFailure(w, r, err)
			}
		})
	}
	return t
}

// serve handles only the transfer namespaces; unknown paths inside them get
// typed errors instead of the mux's plain-text defaults.
func (t *transferRoutes) serve(w http.ResponseWriter, r *http.Request) bool {
	inside := false
	for _, prefix := range []string{"/vault", "/trash", "/uploads", "/catalog", "/files", "/directories"} {
		inside = inside || r.URL.Path == api.BasePath+prefix || strings.HasPrefix(r.URL.Path, api.BasePath+prefix+"/")
	}
	if !inside {
		return false
	}
	if _, pattern := t.mux.Handler(r); pattern == "" {
		writeError(w, r, 404, api.NotFound, "Endpoint not found or method not allowed")
		return true
	}
	t.mux.ServeHTTP(w, r)
	return true
}

func pathIndex(r *http.Request) (int64, error) {
	value := r.PathValue("index")
	index, err := strconv.ParseInt(value, 10, 64)
	if err != nil || index < 0 || strconv.FormatInt(index, 10) != value {
		return 0, api.Error{Code: api.InvalidRequest, Message: "Chunk index must be a canonical non-negative integer"}
	}
	return index, nil
}

func (t *transferRoutes) create(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	r.Body = http.MaxBytesReader(w, r.Body, api.MaxAuthenticationBytes)
	request, err := api.DecodeCreateUpload(r.Body, t.service.Limits())
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return err
		}
		return api.Error{Code: api.InvalidRequest, Message: "Send a valid upload request within the server's advertised limits"}
	}
	upload, created, err := t.service.Create(r.Context(), account, r.Header.Get(api.IdempotencyKeyHeader), request)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, r, status, upload)
	return nil
}

// batch reads the JSON header of the declared length, then streams each
// file's bytes straight into the object store.
func (t *transferRoutes) batch(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	limits, batch := t.service.Limits(), *Capabilities().Batch
	header, err := strconv.ParseInt(r.Header.Get(api.BatchHeaderBytesHeader), 10, 64)
	if err != nil || header <= 0 || r.ContentLength < header || r.Header.Get("Content-Encoding") != "" {
		return api.Error{Code: api.InvalidRequest, Message: "Send an uncompressed batch with its header length and a Content-Length"}
	}
	if header > batch.MaxHeaderBytes || r.ContentLength > batch.MaxBytes {
		return api.Error{Code: api.RequestTooLarge, Message: "Batch exceeds the server's advertised batch limits"}
	}
	// A large batch needs longer than the server's per-request deadline.
	controller, deadline := http.NewResponseController(w), time.Now().Add(api.BatchTimeout(r.ContentLength))
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
	r.Body = http.MaxBytesReader(w, r.Body, r.ContentLength)
	request, err := api.DecodeBatchUpload(io.LimitReader(r.Body, header), limits, batch)
	if err != nil {
		return api.Error{Code: api.InvalidRequest, Message: "Send a valid batch of small files within the server's advertised limits"}
	}
	var data int64
	for _, file := range request.Files {
		data += file.TransmittedBytes
	}
	if data != r.ContentLength-header {
		return api.Error{Code: api.InvalidRequest, Message: "Batch length does not match its declared files"}
	}
	results, err := t.service.UploadBatch(r.Context(), account, request, r.Body)
	if err != nil {
		return err
	}
	writeJSON(w, r, http.StatusOK, api.BatchUploadResponse{Results: results})
	return nil
}

func (t *transferRoutes) get(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	upload, err := t.service.Get(r.Context(), account, protocol.ID(r.PathValue("upload")))
	if err == nil {
		writeJSON(w, r, 200, upload)
	}
	return err
}

func (t *transferRoutes) missing(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	missing, err := t.service.Missing(r.Context(), account, protocol.ID(r.PathValue("upload")))
	if err == nil {
		writeJSON(w, r, 200, missing)
	}
	return err
}

func (t *transferRoutes) putChunk(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	index, err := pathIndex(r)
	if err != nil {
		return err
	}
	if r.ContentLength <= 0 || r.Header.Get("Content-Encoding") != "" {
		return api.Error{Code: api.InvalidRequest, Message: "Send the exact uncompressed chunk bytes with a Content-Length"}
	}
	if r.ContentLength > t.service.Limits().MaxChunkBytes {
		return api.Error{Code: api.RequestTooLarge, Message: "Chunk exceeds the server's advertised maximum size"}
	}
	r.Body = progressReader{http.MaxBytesReader(w, r.Body, r.ContentLength), t.progress(w, r)}
	acknowledgement, created, err := t.service.PutChunk(r.Context(), account, protocol.ID(r.PathValue("upload")), index, r.ContentLength, protocol.Digest(r.Header.Get(api.ChunkDigestHeader)), r.Body)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, r, status, acknowledgement)
	return nil
}

func (t *transferRoutes) finalize(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, t.service.Limits().MaxManifestBytes))
	if err != nil {
		return err
	}
	result, err := t.service.Finalize(r.Context(), account, protocol.ID(r.PathValue("upload")), body)
	if err == nil {
		writeJSON(w, r, 200, result)
	}
	return err
}

func (t *transferRoutes) catalog(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	query := r.URL.Query()
	limit := api.DefaultPageSize
	if raw := query.Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(value) != raw {
			return api.Error{Code: api.InvalidRequest, Message: "Invalid catalog page limit"}
		}
		limit = value
	}
	for _, name := range []string{"parent_id", "limit", "cursor"} {
		if len(query[name]) > 1 {
			return api.Error{Code: api.InvalidRequest, Message: "Duplicate catalog query parameter"}
		}
	}
	page, err := t.service.CatalogPage(r.Context(), account, protocol.ID(query.Get("parent_id")), api.PageRequest{Limit: limit, Cursor: api.Cursor(query.Get("cursor"))})
	if err == nil {
		pageWithoutLinks(r, &page)
		writeJSON(w, r, 200, page)
	}
	return err
}

func (t *transferRoutes) catalogChanges(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	if len(r.URL.Query()["after"]) != 1 {
		return api.Error{Code: api.InvalidRequest, Message: "Send one catalog revision"}
	}
	result, err := t.service.CatalogChanges(r.Context(), account, protocol.Revision(r.URL.Query().Get("after")))
	if err == nil {
		writeJSON(w, r, 200, result)
	}
	return err
}

func (t *transferRoutes) manifest(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	manifest, err := t.service.Manifest(r.Context(), account, protocol.ID(r.PathValue("file")), protocol.ID(r.PathValue("version")))
	if err != nil {
		return err
	}
	// The exact stored bytes are returned, never a re-encoding.
	w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
	w.WriteHeader(200)
	_, _ = w.Write(manifest)
	return nil
}

func (t *transferRoutes) chunk(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	index, err := pathIndex(r)
	if err != nil {
		return err
	}
	object, chunk, err := t.service.OpenChunk(r.Context(), account, protocol.ID(r.PathValue("file")), protocol.ID(r.PathValue("version")), index)
	if err != nil {
		return err
	}
	defer object.Close()
	stopClose := context.AfterFunc(r.Context(), func() { _ = object.Close() })
	defer stopClose()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(chunk.Bytes, 10))
	w.Header().Set(api.ChunkDigestHeader, string(chunk.SHA256))
	w.WriteHeader(200)
	// The client verifies the digest; a short copy surfaces there as a mismatch.
	n, _ := io.Copy(progressWriter{w, t.progress(w, r)}, io.LimitReader(object, chunk.Bytes))
	t.service.RecordTraffic(account, n, 0, 0)
	return nil
}

func (t *transferRoutes) directory(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	request, err := api.DecodeCreateDirectory(http.MaxBytesReader(w, r.Body, api.MaxControlBytes), vault.Formats)
	if err != nil {
		return api.Error{Code: api.InvalidRequest, Message: "Send a valid directory name and parent"}
	}
	entry, err := t.service.CreateDirectory(r.Context(), account, request)
	if err == nil {
		writeJSON(w, r, 201, entry)
	}
	return err
}

func (t *transferRoutes) deleteEntry(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	if err := t.service.DeleteEntry(r.Context(), account, protocol.ID(r.PathValue("entry"))); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (t *transferRoutes) cancel(w http.ResponseWriter, r *http.Request, account protocol.ID) error {
	id := protocol.ID(r.PathValue("upload"))
	if err := t.service.Cancel(r.Context(), account, id); err != nil {
		return err
	}
	upload, err := t.service.Get(r.Context(), account, id)
	if err != nil {
		return err
	}
	writeJSON(w, r, http.StatusOK, upload)
	return nil
}

// monitorSession cancels in-flight work as well as rejecting its next request.
func monitorSession(w http.ResponseWriter, r *http.Request, accounts *auth.Service, token string) func() {
	ctx, cancel := context.WithCancel(r.Context())
	*r = *r.WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Only a rejected session cuts the request off. The handler
				// finishing cancels this check, and a busy database can fail
				// it; neither may discard a response that is being sent.
				if _, err := accounts.Authorize(ctx, token); errors.Is(err, auth.ErrCredentials) && ctx.Err() == nil {
					cancel()
					controller := http.NewResponseController(w)
					_ = controller.SetReadDeadline(time.Now())
					_ = controller.SetWriteDeadline(time.Now())
					if r.Body != nil {
						_ = r.Body.Close()
					}
					return
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}
