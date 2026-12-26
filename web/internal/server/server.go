package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
)

// GatewayPrefix is the unified fnOS gateway prefix the app is mounted under.
const GatewayPrefix = "/app/moyue"

const minimalIndex = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>墨阅</title></head>
<body><main><h1>墨阅</h1><p>前端资源尚未部署。</p></main></body></html>
`

// Options configures a Server.
type Options struct {
	DataDir    string
	LibraryDir string
	// Static is the filesystem containing the built frontend (index.html at the
	// root). Nil yields a minimal placeholder page.
	Static  fs.FS
	Version string
	Logger  *log.Logger
}

// Server is the Moyue HTTP handler. It serves the JSON API under /api and the
// embedded frontend at /, and the same routes under the /app/moyue gateway
// prefix.
type Server struct {
	store     *Store
	static    fs.FS
	version   string
	logger    *log.Logger
	indexHTML []byte
}

// New builds a Server and performs the initial library scan.
func New(opt Options) (*Server, error) {
	logger := opt.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	if opt.Version == "" {
		opt.Version = Version
	}
	store, err := NewStore(opt.DataDir, opt.LibraryDir, logger)
	if err != nil {
		return nil, err
	}
	s := &Server{
		store:   store,
		static:  opt.Static,
		version: opt.Version,
		logger:  logger,
	}
	if s.static == nil {
		s.static = emptyFS{}
	}
	s.indexHTML = []byte(minimalIndex)
	if raw, err := fs.ReadFile(s.static, "index.html"); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		s.indexHTML = raw
	}
	return s, nil
}

// Store exposes the backing store (used by main and tests).
func (s *Server) Store() *Store { return s.store }

type emptyFS struct{}

func (emptyFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

// stripPrefix removes the gateway prefix from a request path. It reports
// whether the path was under the prefix and returns the remaining path ("/"
// for the prefix itself).
func stripPrefix(p string) (string, bool) {
	if p == GatewayPrefix {
		return "/", true
	}
	if strings.HasPrefix(p, GatewayPrefix+"/") {
		return strings.TrimPrefix(p, GatewayPrefix), true
	}
	return "", false
}

// ServeHTTP dispatches API and static requests, with or without the gateway
// prefix.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := ""
	if rest, ok := stripPrefix(r.URL.Path); ok {
		prefix = GatewayPrefix
		if rest == "" {
			rest = "/"
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = rest
		r2.URL.RawPath = ""
		r = r2
	}
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		s.handleAPI(w, r)
		return
	}
	s.serveStatic(w, r, prefix)
}

// ---------------------------------------------------------------------------
// Static frontend
// ---------------------------------------------------------------------------

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, prefix string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "方法不允许")
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" || name == "index.html" {
		s.serveIndex(w, r, prefix)
		return
	}
	clean, ok := cleanZipPath(name)
	if !ok {
		// Traversal or malformed path: serve the SPA shell so client-side
		// routing cannot be used to probe files.
		s.serveIndex(w, r, prefix)
		return
	}
	info, err := fs.Stat(s.static, clean)
	if err != nil || info.IsDir() {
		if path.Ext(clean) == "" {
			s.serveIndex(w, r, prefix)
			return
		}
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	f, err := s.static.Open(clean)
	if err != nil {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", staticContentType(clean))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	setStaticCache(w, strings.ToLower(path.Ext(clean)))
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, clean, info.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法读取资源")
		return
	}
	http.ServeContent(w, r, clean, info.ModTime(), bytes.NewReader(data))
}

func staticContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".xml":
		return "application/xml; charset=utf-8"
	}
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(name))); t != "" {
		return t
	}
	return "application/octet-stream"
}

// setStaticCache sets caching headers: revalidate HTML/JS/CSS (the assets have
// no content hashes in their names), cache fonts and images for a week.
func setStaticCache(w http.ResponseWriter, ext string) {
	switch ext {
	case ".woff", ".woff2", ".ttf", ".otf", ".eot", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico", ".avif":
		w.Header().Set("Cache-Control", "public, max-age=604800")
	default:
		w.Header().Set("Cache-Control", "no-cache")
	}
}

// serveIndex serves the SPA shell. It injects a <base> element so relative
// asset and API URLs resolve correctly under the gateway prefix or a nested
// fallback route, and exposes the mount prefix to scripts.
func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request, prefix string) {
	body := s.renderIndex(prefix, r.URL.Path)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func (s *Server) renderIndex(prefix, reqPath string) []byte {
	index := s.indexHTML
	base := ""
	if prefix != "" {
		base = prefix + "/"
	} else if reqPath != "/" {
		base = "/"
	}
	if base != "" && !containsBaseTag(index) {
		index = injectBefore(index, []byte(`<base href="`+base+`">`))
	}
	if !bytes.Contains(index, []byte("__MOYUE_PREFIX__")) {
		boot := []byte(`<script>window.__MOYUE_PREFIX__=` + strconv.Quote(prefix) + `;</script>`)
		index = injectBefore(index, boot)
	}
	return index
}

func containsBaseTag(b []byte) bool {
	return indexFold(b, []byte("<base")) >= 0
}

// injectBefore inserts tag before the closing </head> if present, otherwise
// before the first <script> or <body>, otherwise at the start of the document.
func injectBefore(index, tag []byte) []byte {
	pos := -1
	for _, marker := range [][]byte{[]byte("</head>"), []byte("<body"), []byte("<script")} {
		if p := indexFold(index, marker); p >= 0 && (pos < 0 || p < pos) {
			pos = p
		}
	}
	if pos < 0 {
		pos = 0
	}
	if pos == 0 {
		// Put the tag after a doctype if there is one.
		if bytes.HasPrefix(bytes.TrimSpace(index), []byte("<!doctype")) || bytes.HasPrefix(bytes.TrimSpace(index), []byte("<!DOCTYPE")) {
			if e := bytes.IndexByte(index, '>'); e >= 0 {
				pos = e + 1
			}
		}
	}
	out := make([]byte, 0, len(index)+len(tag)+1)
	out = append(out, index[:pos]...)
	out = append(out, '\n')
	out = append(out, tag...)
	out = append(out, index[pos:]...)
	return out
}

// indexFold returns the index of the first case-insensitive ASCII occurrence
// of needle in hay, or -1.
func indexFold(hay, needle []byte) int {
	if len(needle) == 0 || len(needle) > len(hay) {
		return -1
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		ok := true
		for j := 0; j < len(needle); j++ {
			a, b := hay[i+j], needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// JSON helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"响应编码失败"}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

const maxJSONBody = 1 << 20

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("JSON 后存在多余内容")
	}
	return nil
}

func methodAllowed(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeError(w, http.StatusMethodNotAllowed, "方法不允许")
	return false
}

// ---------------------------------------------------------------------------
// Requests: user identity
// ---------------------------------------------------------------------------

// requestUID extracts the sanitized user id from X-Trim-Userid, falling back
// to "local". The result matches [A-Za-z0-9_-]{1,64}.
func requestUID(r *http.Request) string {
	var sb strings.Builder
	for _, c := range r.Header.Get("X-Trim-Userid") {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			sb.WriteRune(c)
		}
	}
	uid := sb.String()
	if len(uid) > 64 {
		uid = uid[:64]
	}
	if uid == "" {
		return "local"
	}
	return uid
}

// decodeHeaderText percent-decodes a header value when it carries a valid
// percent-encoded UTF-8 payload. Browsers cannot send non-ASCII header bytes,
// so the frontend encodes the display name; a raw (unencoded) value from a
// proxy passes through unchanged.
func decodeHeaderText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.Contains(raw, "%") {
		return raw
	}
	if dec, err := url.PathUnescape(raw); err == nil && dec != raw {
		return dec
	}
	return raw
}

func sanitizeDisplayName(s string) string {
	s = decodeHeaderText(s)
	var sb strings.Builder
	n := 0
	for _, c := range s {
		if unicode.IsControl(c) || c == '\u200b' || c == '\u2028' || c == '\u2029' {
			continue
		}
		if n >= 128 {
			break
		}
		sb.WriteRune(c)
		n++
	}
	return strings.Join(strings.Fields(sb.String()), " ")
}

func requestName(r *http.Request, uid string) string {
	if name := sanitizeDisplayName(r.Header.Get("X-Trim-Username")); name != "" {
		return name
	}
	if name := sanitizeDisplayName(r.Header.Get("X-Trim-Name")); name != "" {
		return name
	}
	return uid
}

// ---------------------------------------------------------------------------
// API router
// ---------------------------------------------------------------------------

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// parts[0] is "api" because ServeHTTP routes /api here.
	if len(parts) < 2 || parts[0] != "api" {
		writeError(w, http.StatusNotFound, "接口不存在")
		return
	}
	uid := requestUID(r)
	switch parts[1] {
	case "health":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.version})
	case "me":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": uid, "name": requestName(r, uid)})
	case "library":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"books": s.store.List(uid)})
	case "search":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		writeJSON(w, http.StatusOK, map[string]any{
			"query":   q,
			"results": s.store.SearchLibrary(q, GlobalSearchLimit),
		})
	case "scan":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodPost) {
			return
		}
		if err := s.store.Scan(); err != nil {
			s.logger.Printf("扫描书库失败: %v", err)
			writeError(w, http.StatusInternalServerError, "扫描书库失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"books": s.store.List(uid)})
	case "upload":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodPost) {
			return
		}
		s.handleUpload(w, r, uid)
	case "settings":
		if len(parts) != 2 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, s.store.GetSettings(uid))
		case http.MethodPut:
			var cfg Settings
			if err := decodeJSONBody(w, r, &cfg); err != nil {
				writeError(w, http.StatusBadRequest, "设置 JSON 无效")
				return
			}
			norm, err := s.store.SetSettings(uid, cfg)
			if err != nil {
				s.writeStoreError(w, err)
				return
			}
			_ = norm
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			methodAllowed(w, r, http.MethodGet, http.MethodPut)
		}
	case "books":
		s.handleBooks(w, r, uid, parts)
	default:
		writeError(w, http.StatusNotFound, "接口不存在")
	}
}

func (s *Server) handleBooks(w http.ResponseWriter, r *http.Request, uid string, parts []string) {
	if len(parts) < 3 {
		writeError(w, http.StatusNotFound, "接口不存在")
		return
	}
	id := parts[2]
	if len(parts) == 3 {
		switch r.Method {
		case http.MethodGet:
			book, chapters, _, err := s.store.Get(uid, id)
			if err != nil {
				s.writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"book":     book,
				"chapters": chapters,
				"progress": book.Progress,
			})
		case http.MethodDelete:
			if err := s.store.Delete(id); err != nil {
				s.writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			methodAllowed(w, r, http.MethodGet, http.MethodDelete)
		}
		return
	}
	sub := parts[3]
	switch sub {
	case "chapters":
		if len(parts) != 5 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		n, err := strconv.Atoi(parts[4])
		if err != nil {
			writeError(w, http.StatusBadRequest, "章节序号无效")
			return
		}
		page, err := s.store.Chapter(id, n)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	case "cover":
		if len(parts) != 4 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		data, mt, err := s.store.Cover(id)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.serveImage(w, r, data, mt)
	case "images":
		if len(parts) != 4 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		data, mt, err := s.store.Image(id, r.URL.Query().Get("path"))
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.serveImage(w, r, data, mt)
	case "search":
		if len(parts) != 4 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if !methodAllowed(w, r, http.MethodGet) {
			return
		}
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		results, err := s.store.SearchBook(id, q, BookSearchLimit)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"query": q, "results": results})
	case "progress":
		if len(parts) != 4 {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if !s.store.Exists(id) {
				s.writeStoreError(w, ErrNotFound)
				return
			}
			writeJSON(w, http.StatusOK, s.store.GetProgress(uid, id))
		case http.MethodPut:
			var p Progress
			if err := decodeJSONBody(w, r, &p); err != nil {
				writeError(w, http.StatusBadRequest, "进度 JSON 无效")
				return
			}
			if _, err := s.store.SetProgress(uid, id, p); err != nil {
				s.writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			methodAllowed(w, r, http.MethodGet, http.MethodPut)
		}
	default:
		writeError(w, http.StatusNotFound, "接口不存在")
	}
}

func (s *Server) serveImage(w http.ResponseWriter, r *http.Request, data []byte, mt string) {
	w.Header().Set("Content-Type", mt)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if mt == "image/svg+xml" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrChapterNotFound),
		errors.Is(err, ErrImageNotFound), errors.Is(err, ErrCoverNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrUnsupportedFile):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.As(err, &maxErr):
		writeError(w, http.StatusRequestEntityTooLarge, "上传数据过大")
	case errors.Is(err, ErrInvalidEPUB):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, ErrBadSettings), errors.Is(err, ErrBadProgress):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.logger.Printf("内部错误: %v", err)
		writeError(w, http.StatusInternalServerError, "服务器内部错误")
	}
}

// ---------------------------------------------------------------------------
// Upload
// ---------------------------------------------------------------------------

// handleUpload streams a multipart upload, importing each file field named
// "file" (or "files"). Fields are processed sequentially; if a later file
// fails, books imported earlier in the same request are rolled back.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, uid string) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes*4+64<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "上传请求必须是 multipart/form-data")
		return
	}
	imported := make([]Book, 0, 4)
	rollback := func() {
		for i := len(imported) - 1; i >= 0; i-- {
			if err := s.store.Delete(imported[i].ID); err != nil && !errors.Is(err, ErrNotFound) {
				s.logger.Printf("警告：回滚书籍 %s 失败: %v", imported[i].ID, err)
			}
		}
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			rollback()
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, "上传数据过大")
			} else {
				writeError(w, http.StatusBadRequest, "上传数据格式错误")
			}
			return
		}
		field := part.FormName()
		if field != "file" && field != "files" {
			_ = part.Close()
			continue
		}
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			rollback()
			writeError(w, http.StatusBadRequest, "文件缺少文件名")
			return
		}
		book, err := s.store.Import(name, part)
		_ = part.Close()
		if err != nil {
			rollback()
			s.writeStoreError(w, err)
			return
		}
		book.Progress = s.store.GetProgress(uid, book.ID)
		imported = append(imported, book)
	}
	if len(imported) == 0 {
		writeError(w, http.StatusBadRequest, "没有收到文件（字段名应为 file）")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"books": imported})
}
