package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func newTestServer(t *testing.T) (*httptest.Server, string, string) {
	t.Helper()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	lib := filepath.Join(root, "library")
	static := fstest.MapFS{
		"index.html":      {Data: []byte(`<!doctype html><html><head><meta charset="utf-8"><title>墨阅</title></head><body><div id="app"></div></body></html>`)},
		"app.js":          {Data: []byte(`console.log("app")`)},
		"app.css":         {Data: []byte(`body{}`)},
		"fonts/ink.woff2": {Data: []byte("wOF2fake")},
		"assets/pic.png":  {Data: []byte("PNGfake")},
	}
	srv, err := New(Options{
		DataDir:    data,
		LibraryDir: lib,
		Static:     static,
		Logger:     log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, data, lib
}

func readFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "epub", "testdata", "dengxiaji.epub"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return data
}

func httpDo(t *testing.T, method, rawURL, uid, name, contentType string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, rd)
	if err != nil {
		t.Fatal(err)
	}
	if uid != "" {
		req.Header.Set("X-Trim-Userid", uid)
	}
	if name != "" {
		req.Header.Set("X-Trim-Username", name)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func mustJSON(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("invalid JSON %q: %v", data, err)
	}
}

type uploadFile struct {
	name string
	data []byte
}

func multipartUpload(t *testing.T, fieldName string, files ...uploadFile) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range files {
		part, err := mw.CreateFormFile(fieldName, f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), mw.FormDataContentType()
}

func upload(t *testing.T, baseURL string, files ...uploadFile) (*http.Response, []byte) {
	t.Helper()
	body, ct := multipartUpload(t, "file", files...)
	return httpDo(t, http.MethodPost, baseURL+"/api/upload", "u1", "", ct, body)
}

type uploadResp struct {
	Books []Book `json:"books"`
}

type libraryResp struct {
	Books []Book `json:"books"`
}

type detailResp struct {
	Book     Book          `json:"book"`
	Chapters []ChapterInfo `json:"chapters"`
	Progress Progress      `json:"progress"`
}

type searchResp struct {
	Query   string      `json:"query"`
	Results []SearchHit `json:"results"`
}

type globalSearchResp struct {
	Query   string            `json:"query"`
	Results []GlobalSearchHit `json:"results"`
}

type errorResp struct {
	Error string `json:"error"`
}

// uploadOne uploads the fixture under the given name and returns the book id.
func uploadOne(t *testing.T, baseURL, name string) string {
	t.Helper()
	resp, body := upload(t, baseURL, uploadFile{name, readFixture(t)})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload %s: status %d: %s", name, resp.StatusCode, body)
	}
	var ur uploadResp
	mustJSON(t, body, &ur)
	if len(ur.Books) != 1 {
		t.Fatalf("upload %s: books = %d", name, len(ur.Books))
	}
	return ur.Books[0].ID
}

// ---------------------------------------------------------------------------
// health / me
// ---------------------------------------------------------------------------

func TestHealthAndMe(t *testing.T) {
	ts, _, _ := newTestServer(t)

	resp, body := httpDo(t, http.MethodGet, ts.URL+"/api/health", "", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("health content-type = %q", ct)
	}
	var h struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	mustJSON(t, body, &h)
	if !h.OK || h.Version != "1.0.0" {
		t.Errorf("health = %+v", h)
	}

	cases := []struct {
		uid, name string
		wantID    string
		wantName  string
	}{
		{"", "", "local", "local"},
		{"user_1-x", "张三", "user_1-x", "张三"},
		{"user_1", "%E5%BC%A0%E4%B8%89", "user_1", "张三"},
		{"a b/../c", "", "abc", "abc"},
		{"!!!", "", "local", "local"},
		{strings.Repeat("x", 80), "", strings.Repeat("x", 64), strings.Repeat("x", 64)},
		{"u2", "  Alice\t ", "u2", "Alice"},
		{"u3", "  %20", "u3", "u3"}, // name decodes to blank -> falls back to uid
	}
	for _, c := range cases {
		resp, body := httpDo(t, http.MethodGet, ts.URL+"/api/me", c.uid, c.name, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("me(%q): status %d", c.uid, resp.StatusCode)
		}
		var me struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		mustJSON(t, body, &me)
		if me.ID != c.wantID {
			t.Errorf("me uid %q => id %q, want %q", c.uid, me.ID, c.wantID)
		}
		if me.Name != c.wantName {
			t.Errorf("me uid %q name %q => name %q, want %q", c.uid, c.name, me.Name, c.wantName)
		}
	}

	// Method and path checks.
	resp, body = httpDo(t, http.MethodPost, ts.URL+"/api/health", "", "", "", []byte("{}"))
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST health status = %d", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); !strings.Contains(allow, "GET") {
		t.Errorf("Allow header = %q", allow)
	}
	var er errorResp
	mustJSON(t, body, &er)
	if er.Error == "" {
		t.Error("405 response missing error message")
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/unknown", "", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown API status = %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// upload
// ---------------------------------------------------------------------------

func TestUploadFlow(t *testing.T) {
	ts, _, lib := newTestServer(t)
	fix := readFixture(t)

	// Traversal in the filename is stripped; the book lands flat in library.
	resp, body := upload(t, ts.URL, uploadFile{"../../evil.epub", fix})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d: %s", resp.StatusCode, body)
	}
	var ur uploadResp
	mustJSON(t, body, &ur)
	if len(ur.Books) != 1 {
		t.Fatalf("books = %d", len(ur.Books))
	}
	b := ur.Books[0]
	wantID := bookIDFor("evil.epub")
	if b.ID != wantID {
		t.Errorf("id = %q, want %q", b.ID, wantID)
	}
	if b.Title != "灯下集" || b.ChapterCount != 3 {
		t.Errorf("book = %+v", b)
	}
	if b.Cover != "api/books/"+wantID+"/cover" {
		t.Errorf("cover = %q", b.Cover)
	}
	if b.UpdatedAt <= 0 {
		t.Errorf("updatedAt = %d", b.UpdatedAt)
	}
	if _, err := os.Stat(filepath.Join(lib, "evil.epub")); err != nil {
		t.Errorf("uploaded file missing: %v", err)
	}

	// Same name again: suffix -2, never overwrite.
	resp, body = upload(t, ts.URL, uploadFile{"evil.epub", fix})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second upload status = %d: %s", resp.StatusCode, body)
	}
	mustJSON(t, body, &ur)
	if ur.Books[0].ID != bookIDFor("evil-2.epub") {
		t.Errorf("second id = %q, want %q", ur.Books[0].ID, bookIDFor("evil-2.epub"))
	}
	if _, err := os.Stat(filepath.Join(lib, "evil-2.epub")); err != nil {
		t.Errorf("evil-2.epub missing: %v", err)
	}
	orig, _ := os.ReadFile(filepath.Join(lib, "evil.epub"))
	if !bytes.Equal(orig, fix) {
		t.Error("existing evil.epub was modified")
	}

	// Multiple files in one request.
	body2, ct := multipartUpload(t, "file", uploadFile{"a.epub", fix}, uploadFile{"b.epub", fix})
	resp, data := httpDo(t, http.MethodPost, ts.URL+"/api/upload", "u1", "", ct, body2)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("multi upload status = %d: %s", resp.StatusCode, data)
	}
	mustJSON(t, data, &ur)
	if len(ur.Books) != 2 {
		t.Errorf("multi upload books = %d", len(ur.Books))
	}

	// Non-EPUB extension -> 400.
	resp, data = upload(t, ts.URL, uploadFile{"notes.txt", []byte("hello")})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("txt upload status = %d: %s", resp.StatusCode, data)
	}
	var rejected errorResp
	mustJSON(t, data, &rejected)
	if rejected.Error == "" {
		t.Error("non-epub upload has empty error")
	}
	if _, err := os.Stat(filepath.Join(lib, "notes.txt")); !os.IsNotExist(err) {
		t.Error("non-epub file should not be stored")
	}

	// Corrupt EPUB -> 422 and no leftover file.
	resp, data = upload(t, ts.URL, uploadFile{"bad.epub", []byte("not a zip")})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("corrupt upload status = %d: %s", resp.StatusCode, data)
	}
	var er errorResp
	mustJSON(t, data, &er)
	if !strings.Contains(er.Error, "EPUB") {
		t.Errorf("corrupt upload error = %q", er.Error)
	}
	if _, err := os.Stat(filepath.Join(lib, "bad.epub")); !os.IsNotExist(err) {
		t.Error("corrupt upload left a file in the library")
	}

	// A failing part rolls back earlier imports of the same request.
	before := len(listFiles(t, lib))
	body3, ct := multipartUpload(t, "file", uploadFile{"good.epub", fix}, uploadFile{"bad2.txt", []byte("x")})
	resp, data = httpDo(t, http.MethodPost, ts.URL+"/api/upload", "u1", "", ct, body3)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("partial upload status = %d: %s", resp.StatusCode, data)
	}
	if _, err := os.Stat(filepath.Join(lib, "good.epub")); !os.IsNotExist(err) {
		t.Error("rolled back book file still exists")
	}
	if after := len(listFiles(t, lib)); after != before {
		t.Errorf("library files before=%d after rollback=%d", before, after)
	}

	// Request with no file field -> 400.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("note", "x")
	_ = mw.Close()
	resp, data = httpDo(t, http.MethodPost, ts.URL+"/api/upload", "u1", "", mw.FormDataContentType(), buf.Bytes())
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty upload status = %d: %s", resp.StatusCode, data)
	}

	// Upload with the alternate "files" field also works.
	body4, ct := multipartUpload(t, "files", uploadFile{"alt.epub", fix})
	resp, data = httpDo(t, http.MethodPost, ts.URL+"/api/upload", "u1", "", ct, body4)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("files-field upload status = %d: %s", resp.StatusCode, data)
	}
}

func listFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// ---------------------------------------------------------------------------
// library, book, chapter, assets, search
// ---------------------------------------------------------------------------

func TestLibraryBookChapterAndAssets(t *testing.T) {
	ts, _, _ := newTestServer(t)
	id := uploadOne(t, ts.URL, "book.epub")

	// Library.
	resp, body := httpDo(t, http.MethodGet, ts.URL+"/api/library", "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("library status = %d: %s", resp.StatusCode, body)
	}
	var lr libraryResp
	mustJSON(t, body, &lr)
	if len(lr.Books) != 1 {
		t.Fatalf("library books = %d", len(lr.Books))
	}
	lb := lr.Books[0]
	if lb.ID != id || lb.Title != "灯下集" || lb.Author != "林见山" || lb.ChapterCount != 3 {
		t.Errorf("library book = %+v", lb)
	}
	if lb.Progress != (Progress{}) {
		t.Errorf("fresh progress = %+v", lb.Progress)
	}
	if strings.HasPrefix(lb.Cover, "/") || lb.Cover != "api/books/"+id+"/cover" {
		t.Errorf("cover url must be relative: %q", lb.Cover)
	}

	// Book detail.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id, "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d: %s", resp.StatusCode, body)
	}
	var dr detailResp
	mustJSON(t, body, &dr)
	if dr.Book.ID != id || len(dr.Chapters) != 3 {
		t.Errorf("detail = %+v chapters=%d", dr.Book, len(dr.Chapters))
	}
	if dr.Chapters[1].Index != 1 || dr.Chapters[1].Title != "第二章 山雨" || dr.Chapters[1].Level != 0 {
		t.Errorf("chapter info = %+v", dr.Chapters[1])
	}
	if dr.Progress != (Progress{}) {
		t.Errorf("detail progress = %+v", dr.Progress)
	}

	// Chapters.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/chapters/0", "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chapter status = %d: %s", resp.StatusCode, body)
	}
	var ch ChapterPage
	mustJSON(t, body, &ch)
	if ch.Index != 0 || ch.Title != "第一章 灯下" || ch.Prev != -1 || ch.Next != 1 {
		t.Errorf("chapter = %+v", ch)
	}
	if ch.CharCount == 0 || !strings.Contains(ch.HTML, "<blockquote>") {
		t.Errorf("chapter html/charCount = %d / %q", ch.CharCount, ch.HTML)
	}
	if strings.Contains(ch.HTML, "<script") {
		t.Error("chapter html contains script")
	}

	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/chapters/1", "u1", "", "", nil)
	mustJSON(t, body, &ch)
	if ch.Prev != 0 || ch.Next != 2 {
		t.Errorf("chapter 1 prev/next = %d/%d", ch.Prev, ch.Next)
	}
	wantImg := `src="api/books/` + id + `/images?path=OEBPS%2Fimages%2Frain.jpg"`
	if !strings.Contains(ch.HTML, wantImg) {
		t.Errorf("chapter 1 html missing %s:\n%s", wantImg, ch.HTML)
	}

	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/chapters/2", "u1", "", "", nil)
	mustJSON(t, body, &ch)
	if ch.Prev != 1 || ch.Next != -1 {
		t.Errorf("last chapter prev/next = %d/%d", ch.Prev, ch.Next)
	}

	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/chapters/9", "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("out-of-range chapter status = %d", resp.StatusCode)
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/chapters/abc", "u1", "", "", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("non-numeric chapter status = %d", resp.StatusCode)
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/nope", "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown book status = %d", resp.StatusCode)
	}

	// Cover.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/cover", "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cover status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("cover content-type = %q", ct)
	}
	if len(body) < 4 || body[0] != 0xFF || body[1] != 0xD8 || body[2] != 0xFF {
		t.Errorf("cover bytes do not look like JPEG (len=%d)", len(body))
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "max-age=") {
		t.Errorf("cover cache-control = %q", cc)
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/nope/cover", "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown cover status = %d", resp.StatusCode)
	}

	// Images.
	rainURL := ts.URL + "/api/books/" + id + "/images?path=" + url.QueryEscape("OEBPS/images/rain.jpg")
	resp, body = httpDo(t, http.MethodGet, rainURL, "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("image status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("image content-type = %q", ct)
	}
	if len(body) < 4 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Error("image bytes do not look like JPEG")
	}
	for _, p := range []string{"../content.opf", "OEBPS/content.opf", "META-INF/container.xml", "OEBPS/images/nope.jpg", "OEBPS/images/../../content.opf", ""} {
		resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/images?path="+url.QueryEscape(p), "u1", "", "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("image path %q status = %d, want 404", p, resp.StatusCode)
		}
	}
	// Case-insensitive lookup of an allowed entry.
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/images?path="+url.QueryEscape("oebps/images/RAIN.jpg"), "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("case-insensitive image lookup status = %d", resp.StatusCode)
	}

	// Book search: Chinese phrase.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/search?q="+url.QueryEscape("山雨"), "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("book search status = %d: %s", resp.StatusCode, body)
	}
	var sr searchResp
	mustJSON(t, body, &sr)
	if sr.Query != "山雨" {
		t.Errorf("search query = %q", sr.Query)
	}
	if len(sr.Results) == 0 {
		t.Fatal("book search returned no results")
	}
	for _, hit := range sr.Results {
		if hit.Chapter != 1 {
			t.Errorf("hit chapter = %d, want 1", hit.Chapter)
		}
		if hit.Title != "第二章 山雨" {
			t.Errorf("hit title = %q", hit.Title)
		}
		if !strings.Contains(hit.Snippet, "山雨") {
			t.Errorf("hit snippet = %q", hit.Snippet)
		}
		if hit.Offset < 0 {
			t.Errorf("hit offset = %d", hit.Offset)
		}
	}
	if len(sr.Results) > BookSearchLimit {
		t.Errorf("too many book search results: %d", len(sr.Results))
	}
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/search?q="+url.QueryEscape("绝无此词xyz"), "u1", "", "", nil)
	mustJSON(t, body, &sr)
	if len(sr.Results) != 0 {
		t.Errorf("unexpected results: %v", sr.Results)
	}
	if sr.Results == nil {
		t.Error("empty search results should encode as [] not null")
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/nope/search?q=x", "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown book search status = %d", resp.StatusCode)
	}

	// Global search.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/search?q="+url.QueryEscape("灯下"), "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("global search status = %d: %s", resp.StatusCode, body)
	}
	var gr globalSearchResp
	mustJSON(t, body, &gr)
	if gr.Query != "灯下" || len(gr.Results) == 0 {
		t.Fatalf("global search = %+v", gr)
	}
	g := gr.Results[0]
	if g.BookID != id || g.BookTitle != "灯下集" || g.Chapter != 0 || g.Title != "第一章 灯下" || !strings.Contains(g.Snippet, "灯下") {
		t.Errorf("global hit = %+v", g)
	}
	if len(gr.Results) > GlobalSearchLimit {
		t.Errorf("too many global results: %d", len(gr.Results))
	}
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/api/search?q=", "u1", "", "", nil)
	mustJSON(t, body, &gr)
	if len(gr.Results) != 0 || gr.Results == nil {
		t.Errorf("empty global search = %+v", gr)
	}
}

// ---------------------------------------------------------------------------
// progress
// ---------------------------------------------------------------------------

func TestProgressPerUserAndClamp(t *testing.T) {
	ts, data, _ := newTestServer(t)
	id := uploadOne(t, ts.URL, "book.epub")

	put := func(uid string, body string) (*http.Response, []byte) {
		return httpDo(t, http.MethodPut, ts.URL+"/api/books/"+id+"/progress", uid, "", "application/json", []byte(body))
	}
	get := func(uid string) Progress {
		resp, body := httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id+"/progress", uid, "", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("get progress status = %d: %s", resp.StatusCode, body)
		}
		var p Progress
		mustJSON(t, body, &p)
		return p
	}

	if p := get("u1"); p != (Progress{}) {
		t.Errorf("initial progress = %+v", p)
	}
	resp, body := put("u1", `{"chapter":1,"scroll":0.5,"percent":50}`)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("put progress = %d %s", resp.StatusCode, body)
	}
	want := Progress{Chapter: 1, Scroll: 0.5, Percent: 50}
	if p := get("u1"); p != want {
		t.Errorf("u1 progress = %+v, want %+v", p, want)
	}
	// Per-user isolation.
	if p := get("u2"); p != (Progress{}) {
		t.Errorf("u2 progress = %+v, want zero", p)
	}
	// Library reflects the user's progress.
	_, body = httpDo(t, http.MethodGet, ts.URL+"/api/library", "u1", "", "", nil)
	var lr libraryResp
	mustJSON(t, body, &lr)
	if lr.Books[0].Progress != want {
		t.Errorf("library progress = %+v", lr.Books[0].Progress)
	}
	_, body = httpDo(t, http.MethodGet, ts.URL+"/api/library", "u2", "", "", nil)
	mustJSON(t, body, &lr)
	if lr.Books[0].Progress != (Progress{}) {
		t.Errorf("library u2 progress = %+v", lr.Books[0].Progress)
	}

	// Out-of-range values are clamped.
	if resp, body := put("u1", `{"chapter":99,"scroll":2,"percent":150}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("clamp put = %d %s", resp.StatusCode, body)
	}
	if p := get("u1"); p != (Progress{Chapter: 2, Scroll: 1, Percent: 100}) {
		t.Errorf("clamped progress = %+v", p)
	}
	if resp, body := put("u1", `{"chapter":-5,"scroll":-3,"percent":-1}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("clamp low put = %d %s", resp.StatusCode, body)
	}
	if p := get("u1"); p != (Progress{}) {
		t.Errorf("clamped low progress = %+v", p)
	}

	// Invalid JSON / unknown book.
	if resp, _ := put("u1", `{`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed progress put status = %d", resp.StatusCode)
	}
	resp, _ = httpDo(t, http.MethodPut, ts.URL+"/api/books/nope/progress", "u1", "", "application/json", []byte(`{"chapter":0}`))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown book progress status = %d", resp.StatusCode)
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/nope/progress", "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown book get progress status = %d", resp.StatusCode)
	}

	// Per-user files exist and are valid JSON; no temp files remain.
	raw, err := os.ReadFile(filepath.Join(data, "users", "u1", "progress.json"))
	if err != nil {
		t.Fatalf("progress file: %v", err)
	}
	var m map[string]Progress
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Errorf("progress file invalid JSON: %v", err)
	}
	if _, ok := m[id]; !ok && len(m) > 0 {
		t.Errorf("progress file missing book: %s", raw)
	}
	for _, e := range listFiles(t, filepath.Join(data, "users", "u1")) {
		if strings.HasPrefix(e, ".tmp-") {
			t.Errorf("leftover temp file %s", e)
		}
	}
}

// ---------------------------------------------------------------------------
// settings
// ---------------------------------------------------------------------------

func TestSettingsDefaultsValidationIsolation(t *testing.T) {
	ts, data, _ := newTestServer(t)
	getCfg := func(uid string) Settings {
		resp, body := httpDo(t, http.MethodGet, ts.URL+"/api/settings", uid, "", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("get settings status = %d: %s", resp.StatusCode, body)
		}
		var s Settings
		mustJSON(t, body, &s)
		return s
	}
	putCfg := func(uid, body string) (*http.Response, []byte) {
		return httpDo(t, http.MethodPut, ts.URL+"/api/settings", uid, "", "application/json", []byte(body))
	}

	def := DefaultSettings()
	if def != (Settings{Theme: "paper", Font: "serif", Size: 19, Line: 1.5}) {
		t.Errorf("default settings = %+v", def)
	}
	if got := getCfg("u1"); got != def {
		t.Errorf("initial settings = %+v, want %+v", got, def)
	}
	resp, body := putCfg("u1", `{"theme":"night","font":"kai","size":22,"line":1.8}`)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("put settings = %d %s", resp.StatusCode, body)
	}
	want := Settings{Theme: "night", Font: "kai", Size: 22, Line: 1.8}
	if got := getCfg("u1"); got != want {
		t.Errorf("settings = %+v, want %+v", got, want)
	}
	if got := getCfg("u2"); got != def {
		t.Errorf("u2 settings = %+v, want defaults", got)
	}

	for _, bad := range []string{
		`{"theme":"neon","font":"serif","size":19,"line":1.5}`,
		`{"theme":"paper","font":"mono","size":19,"line":1.5}`,
		`{"theme":"paper","font":"serif","size":12,"line":1.5}`,
		`{"theme":"paper","font":"serif","size":41,"line":1.5}`,
		`{"theme":"paper","font":"serif","size":19,"line":1.1}`,
		`{"theme":"paper","font":"serif","size":19,"line":3.1}`,
		`{"theme":"night"}`,
		`not json`,
	} {
		resp, body := putCfg("u1", bad)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("bad settings %s => status %d body %s", bad, resp.StatusCode, body)
		}
		var er errorResp
		mustJSON(t, body, &er)
		if er.Error == "" {
			t.Errorf("bad settings %s: empty error", bad)
		}
	}
	// Earlier valid settings survive rejected writes.
	if got := getCfg("u1"); got != want {
		t.Errorf("settings after rejects = %+v, want %+v", got, want)
	}

	// Boundary values accepted.
	resp, body = putCfg("u1", `{"theme":"celadon","font":"sans","size":13,"line":1.2}`)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("min boundary = %d %s", resp.StatusCode, body)
	}
	resp, body = putCfg("u1", `{"theme":"night","font":"serif","size":40,"line":3.0}`)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("max boundary = %d %s", resp.StatusCode, body)
	}

	raw, err := os.ReadFile(filepath.Join(data, "users", "u1", "settings.json"))
	if err != nil {
		t.Fatalf("settings file: %v", err)
	}
	var stored Settings
	if err := json.Unmarshal(raw, &stored); err != nil || stored != (Settings{Theme: "night", Font: "serif", Size: 40, Line: 3.0}) {
		t.Errorf("stored settings = %+v (%v): %s", stored, err, raw)
	}
	// Values persist across a reload of the server against the same dirs.
	srv2, err := New(Options{DataDir: data, LibraryDir: filepath.Join(filepath.Dir(data), "library"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(srv2)
	defer ts2.Close()
	_, body = httpDo(t, http.MethodGet, ts2.URL+"/api/settings", "u1", "", "", nil)
	var reloaded Settings
	mustJSON(t, body, &reloaded)
	if reloaded != (Settings{Theme: "night", Font: "serif", Size: 40, Line: 3.0}) {
		t.Errorf("reloaded settings = %+v", reloaded)
	}
}

// ---------------------------------------------------------------------------
// scan / delete
// ---------------------------------------------------------------------------

func TestScanDeleteAndProgressCleanup(t *testing.T) {
	ts, data, lib := newTestServer(t)
	id := uploadOne(t, ts.URL, "book.epub")
	resp, body := httpDo(t, http.MethodPut, ts.URL+"/api/books/"+id+"/progress", "u1", "", "application/json", []byte(`{"chapter":1,"scroll":0.25,"percent":42}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put progress = %d %s", resp.StatusCode, body)
	}

	// Delete removes file, index entry and every user's progress.
	resp, body = httpDo(t, http.MethodDelete, ts.URL+"/api/books/"+id, "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("delete = %d %s", resp.StatusCode, body)
	}
	if _, err := os.Stat(filepath.Join(lib, "book.epub")); !os.IsNotExist(err) {
		t.Error("deleted file still on disk")
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id, "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted book detail status = %d", resp.StatusCode)
	}
	raw, err := os.ReadFile(filepath.Join(data, "users", "u1", "progress.json"))
	if err != nil {
		t.Fatalf("progress file after delete: %v", err)
	}
	var pm map[string]Progress
	if err := json.Unmarshal(raw, &pm); err != nil || len(pm) != 0 {
		t.Errorf("progress after delete = %v (%v)", pm, err)
	}

	// Re-uploading the same name yields the same id with clean progress.
	id2 := uploadOne(t, ts.URL, "book.epub")
	if id2 != id {
		t.Errorf("re-upload id = %q, want %q", id2, id)
	}
	_, body = httpDo(t, http.MethodGet, ts.URL+"/api/books/"+id2+"/progress", "u1", "", "", nil)
	var p Progress
	mustJSON(t, body, &p)
	if p != (Progress{}) {
		t.Errorf("progress leaked after delete: %+v", p)
	}

	// Delete unknown id -> 404.
	resp, _ = httpDo(t, http.MethodDelete, ts.URL+"/api/books/doesnotexist", "u1", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("delete unknown status = %d", resp.StatusCode)
	}

	// Scan picks up files copied into the library directly.
	fix := readFixture(t)
	if err := os.WriteFile(filepath.Join(lib, "side.epub"), fix, 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body = httpDo(t, http.MethodPost, ts.URL+"/api/scan", "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scan status = %d: %s", resp.StatusCode, body)
	}
	var lr libraryResp
	mustJSON(t, body, &lr)
	if len(lr.Books) != 2 {
		t.Errorf("books after scan = %d, want 2", len(lr.Books))
	}
	// Removing a file externally and rescanning drops it.
	if err := os.Remove(filepath.Join(lib, "side.epub")); err != nil {
		t.Fatal(err)
	}
	resp, body = httpDo(t, http.MethodPost, ts.URL+"/api/scan", "u1", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rescan status = %d: %s", resp.StatusCode, body)
	}
	mustJSON(t, body, &lr)
	if len(lr.Books) != 1 {
		t.Errorf("books after removing side.epub = %d, want 1", len(lr.Books))
	}
}

// ---------------------------------------------------------------------------
// gateway prefix and static frontend
// ---------------------------------------------------------------------------

func TestPrefixAndStatic(t *testing.T) {
	ts, _, _ := newTestServer(t)

	// API under the gateway prefix and at the root.
	for _, path := range []string{"/api/health", "/app/moyue/api/health"} {
		resp, body := httpDo(t, http.MethodGet, ts.URL+path, "", "", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d: %s", path, resp.StatusCode, body)
		}
	}
	resp, body := httpDo(t, http.MethodGet, ts.URL+"/app/moyue/api/me", "u9", "王五", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prefixed me = %d", resp.StatusCode)
	}
	var me struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	mustJSON(t, body, &me)
	if me.ID != "u9" || me.Name != "王五" {
		t.Errorf("prefixed me = %+v", me)
	}

	// Index with base injection.
	for _, path := range []string{"/app/moyue", "/app/moyue/", "/app/moyue/index.html"} {
		resp, body := httpDo(t, http.MethodGet, ts.URL+path, "", "", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET %s content-type = %q", path, ct)
		}
		html := string(body)
		if !strings.Contains(html, `<base href="/app/moyue/">`) {
			t.Errorf("GET %s missing base tag:\n%s", path, html)
		}
		if !strings.Contains(html, `__MOYUE_PREFIX__="/app/moyue"`) {
			t.Errorf("GET %s missing prefix boot:\n%s", path, html)
		}
		if !strings.Contains(html, `id="app"`) {
			t.Errorf("GET %s does not serve the frontend index", path)
		}
	}
	// Root index: no base needed.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/", "", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET / = %d", resp.StatusCode)
	}
	if strings.Contains(string(body), "<base ") {
		t.Errorf("root index should not get a base tag:\n%s", body)
	}
	if !strings.Contains(string(body), `__MOYUE_PREFIX__=""`) {
		t.Errorf("root index missing empty prefix boot:\n%s", body)
	}

	// SPA fallback with base for nested routes.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/app/moyue/books/abc", "", "", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `<base href="/app/moyue/">`) {
		t.Errorf("prefixed SPA fallback = %d:\n%s", resp.StatusCode, body)
	}
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/books/abc", "", "", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `<base href="/">`) {
		t.Errorf("root SPA fallback = %d:\n%s", resp.StatusCode, body)
	}

	// Assets and cache headers.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/app/moyue/app.js", "", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET app.js = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("app.js content-type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("app.js cache-control = %q", cc)
	}
	if !strings.Contains(string(body), "console.log") {
		t.Errorf("app.js body = %q", body)
	}
	for _, path := range []string{"/fonts/ink.woff2", "/app/moyue/fonts/ink.woff2"} {
		resp, _ = httpDo(t, http.MethodGet, ts.URL+path, "", "", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "font/woff2" {
			t.Errorf("%s content-type = %q", path, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=604800" {
			t.Errorf("%s cache-control = %q", path, cc)
		}
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/app/moyue/assets/pic.png", "", "", "", nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
		t.Errorf("pic.png = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	// Missing asset -> JSON 404 (not the SPA shell); traversal -> shell.
	resp, body = httpDo(t, http.MethodGet, ts.URL+"/app/moyue/missing.js", "", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing asset status = %d", resp.StatusCode)
	}
	var er errorResp
	mustJSON(t, body, &er)
	if er.Error == "" {
		t.Error("missing asset error body empty")
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/nope.png", "", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing png status = %d", resp.StatusCode)
	}

	// Method / path checks for static and API.
	resp, _ = httpDo(t, http.MethodPost, ts.URL+"/app/moyue/app.js", "", "", "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST static status = %d", resp.StatusCode)
	}
	resp, _ = httpDo(t, http.MethodPost, ts.URL+"/app/moyue/api/health", "", "", "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST prefixed health status = %d", resp.StatusCode)
	}
	resp, _ = httpDo(t, http.MethodGet, ts.URL+"/app/moyue/api/nope", "", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown prefixed API status = %d", resp.StatusCode)
	}
	// HEAD on the index returns headers with no body.
	resp, body = httpDo(t, http.MethodHead, ts.URL+"/", "", "", "", nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Errorf("HEAD / = %d, body %d bytes", resp.StatusCode, len(body))
	}
}

// ---------------------------------------------------------------------------
// search helpers
// ---------------------------------------------------------------------------

func TestSearchHelpers(t *testing.T) {
	if got := asciiLower("Hello 世界 AbC"); got != "hello 世界 abc" {
		t.Errorf("asciiLower = %q", got)
	}
	if len(asciiLower("Ü")) != len("Ü") {
		t.Error("asciiLower changed byte length")
	}

	text := "Hello hello 你好山雨世界"
	hits := searchChapterText(text, "hello", 10)
	if len(hits) != 2 {
		t.Fatalf("ascii hits = %d: %+v", len(hits), hits)
	}
	if hits[0].Offset != 0 || hits[1].Offset != 6 {
		t.Errorf("offsets = %d, %d", hits[0].Offset, hits[1].Offset)
	}
	hits = searchChapterText("甲乙丙山雨丁", "山雨", 10)
	if len(hits) != 1 || hits[0].Offset != 3 {
		t.Errorf("chinese hit = %+v", hits)
	}
	if got := searchChapterText("aaaa", "a", 2); len(got) != 2 {
		t.Errorf("limit not honored: %d", len(got))
	}

	long := strings.Repeat("甲", 100) + "目标" + strings.Repeat("乙", 100)
	idx := strings.Index(long, "目标")
	snip := snippetAt(long, idx)
	if !strings.Contains(snip, "目标") {
		t.Errorf("snippet missing match: %q", snip)
	}
	if n := utf8.RuneCountInString(snip); n > snippetRunes+2 {
		t.Errorf("snippet length = %d runes, want <= %d", n, snippetRunes+2)
	}
	if !strings.HasPrefix(snip, "…") || !strings.HasSuffix(snip, "…") {
		t.Errorf("snippet should be elided at both ends: %q", snip)
	}
	short := "短文本山雨"
	if got := snippetAt(short, strings.Index(short, "山雨")); got != short {
		t.Errorf("short snippet = %q", got)
	}
}

// ---------------------------------------------------------------------------
// concurrency
// ---------------------------------------------------------------------------

func TestConcurrentUploadAndProgress(t *testing.T) {
	ts, _, lib := newTestServer(t)
	fix := readFixture(t)

	// Concurrent uploads with the same name must never overwrite each other.
	const nUploads = 6
	var wg sync.WaitGroup
	ids := make(chan string, nUploads)
	errs := make(chan string, nUploads*2)
	for i := 0; i < nUploads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			part, err := mw.CreateFormFile("file", "same.epub")
			if err != nil {
				errs <- err.Error()
				return
			}
			if _, err := part.Write(fix); err != nil {
				errs <- err.Error()
				return
			}
			_ = mw.Close()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/upload", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err.Error()
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				errs <- "status " + resp.Status + ": " + string(body)
				return
			}
			var ur uploadResp
			if err := json.Unmarshal(body, &ur); err != nil || len(ur.Books) != 1 {
				errs <- "bad response: " + string(body)
				return
			}
			ids <- ur.Books[0].ID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	idSet := map[string]bool{}
	for id := range ids {
		idSet[id] = true
	}
	if len(idSet) != nUploads {
		t.Errorf("unique ids = %d, want %d", len(idSet), nUploads)
	}
	if files := listFiles(t, lib); len(files) != nUploads {
		t.Errorf("library files = %v, want %d distinct files", files, nUploads)
	}
	var id string
	for k := range idSet {
		id = k
	}

	// Concurrent progress writes/reads for one user.
	const writers = 8
	const perWriter = 8
	wg = sync.WaitGroup{}
	concErrs := make(chan string, writers+8)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				body := `{"chapter":` + itoa(w%3) + `,"scroll":0.5,"percent":` + itoa(w*10) + `}`
				req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/books/"+id+"/progress", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Trim-Userid", "race")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					concErrs <- err.Error()
					return
				}
				bodyBytes, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					concErrs <- "progress status " + resp.Status + ": " + string(bodyBytes)
					return
				}
				req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/ibrary"+id, nil)
				_ = req2
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/library", nil)
				req.Header.Set("X-Trim-Userid", "race")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					concErrs <- err.Error()
					return
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					concErrs <- "library status " + resp.Status
					return
				}
			}
		}()
	}
	wg.Wait()
	close(concErrs)
	for e := range concErrs {
		t.Error(e)
	}
	// Final state is valid and in range.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/books/"+id+"/progress", nil)
	req.Header.Set("X-Trim-Userid", "race")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var p Progress
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("final progress JSON: %v: %s", err, body)
	}
	if p.Chapter < 0 || p.Chapter > 2 || p.Scroll < 0 || p.Scroll > 1 || p.Percent < 0 || p.Percent > 100 {
		t.Errorf("final progress out of range: %+v", p)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
