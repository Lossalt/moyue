package epub

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func fixturePath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("testdata", "dengxiaji.epub")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("missing fixture %s: %v", p, err)
	}
	return p
}

func TestParseFixture(t *testing.T) {
	book, err := ParseFile(fixturePath(t), "bookid")
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if book.Title != "灯下集" {
		t.Errorf("title = %q, want 灯下集", book.Title)
	}
	if book.Author != "林见山" {
		t.Errorf("author = %q, want 林见山", book.Author)
	}
	if len(book.Chapters) != 3 {
		t.Fatalf("chapters = %d, want 3", len(book.Chapters))
	}
	wantTitles := []string{"第一章 灯下", "第二章 山雨", "第三章 远行"}
	for i, want := range wantTitles {
		if book.Chapters[i].Title != want {
			t.Errorf("chapter %d title = %q, want %q", i, book.Chapters[i].Title, want)
		}
		if book.Chapters[i].CharCount == 0 {
			t.Errorf("chapter %d charCount is 0", i)
		}
		if book.Chapters[i].Level != 0 {
			t.Errorf("chapter %d level = %d, want 0", i, book.Chapters[i].Level)
		}
	}
	if book.CoverPath != "OEBPS/images/cover.jpg" {
		t.Errorf("cover = %q", book.CoverPath)
	}
	if book.CoverMediaType != "image/jpeg" {
		t.Errorf("cover media type = %q", book.CoverMediaType)
	}
	ch2 := book.Chapters[1].HTML
	wantImg := `src="api/books/bookid/images?path=OEBPS%2Fimages%2Frain.jpg"`
	if !strings.Contains(ch2, wantImg) {
		t.Errorf("chapter 2 html missing rewritten image %s:\n%s", wantImg, ch2)
	}
	if !strings.Contains(ch2, `alt="山雨欲来"`) {
		t.Errorf("chapter 2 html lost image alt:\n%s", ch2)
	}
	if !strings.Contains(book.Chapters[0].HTML, "<blockquote>") {
		t.Errorf("chapter 1 html should keep blockquote:\n%s", book.Chapters[0].HTML)
	}
	if !strings.Contains(book.Chapters[0].Text, "灯下") {
		t.Errorf("chapter 1 text missing content: %q", book.Chapters[0].Text)
	}
	if _, ok := book.Images["OEBPS/images/rain.jpg"]; !ok {
		t.Errorf("images map missing rain.jpg: %v", book.Images)
	}
}

func TestSanitizeStripsActiveContent(t *testing.T) {
	raw := `<!doctype html><html><head><title>章节</title>
<script>alert(1)</script><style>p{color:red}</style></head>
<body>
<h1 onclick="evil()" style="color:red" class="x">标题一</h1>
<p>正文<strong>加粗</strong><em>斜体</em><span id="s">片段</span></p>
<script>alert('x')</script>
<a href="javascript:alert(1)">链接文字</a>
<img src="../images/pic.png" alt="图" onerror="alert(1)">
<img src="https://evil.example/x.png" alt="外链">
<img src="data:image/png;base64,AAAA">
<img src="./missing.png">
<ul><li>项一</li></ul>
<table><tr><td colspan="2">单元格</td></tr></table>
<div style="display:none">隐藏</div>
<iframe src="https://evil.example"></iframe>
<p>结尾 &amp; &lt;b&gt;</p>
</body></html>`
	res := SanitizeXHTML([]byte(raw), SanitizeOptions{
		BookID:     "bk123",
		BasePath:   "OEBPS/text/ch1.xhtml",
		Images:     map[string]string{"OEBPS/images/pic.png": "image/png"},
		ImageLower: map[string]string{"oebps/images/pic.png": "OEBPS/images/pic.png"},
	})
	wantImg := `<img src="api/books/bk123/images?path=OEBPS%2Fimages%2Fpic.png" alt="图">`
	if !strings.Contains(res.HTML, wantImg) {
		t.Errorf("internal image not rewritten: %s\n%s", wantImg, res.HTML)
	}
	if strings.Count(res.HTML, "<img") != 1 {
		t.Errorf("expected exactly 1 image, got %d:\n%s", strings.Count(res.HTML, "<img"), res.HTML)
	}
	for _, bad := range []string{"script", "alert", "onclick", "onerror", "style=", "javascript", "http", "data:", "evil", "iframe", "隐藏", "class=", "id=", "<a "} {
		if strings.Contains(res.HTML, bad) {
			t.Errorf("sanitized html still contains %q:\n%s", bad, res.HTML)
		}
		if strings.Contains(res.Text, bad) && bad != "style=" {
			t.Errorf("plain text still contains %q: %q", bad, res.Text)
		}
	}
	if !strings.Contains(res.HTML, `<td colspan="2">`) {
		t.Errorf("table cell colspan lost:\n%s", res.HTML)
	}
	if !strings.Contains(res.HTML, "<strong>加粗</strong>") {
		t.Errorf("strong lost:\n%s", res.HTML)
	}
	for _, want := range []string{"标题一", "链接文字", "项一", "单元格", "结尾 & <b>"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("plain text missing %q: %q", want, res.Text)
		}
	}
	if res.FirstHeading != "标题一" {
		t.Errorf("FirstHeading = %q", res.FirstHeading)
	}
	if res.DocTitle != "章节" {
		t.Errorf("DocTitle = %q", res.DocTitle)
	}
	if res.CharCount != utf8.RuneCountInString(res.Text) {
		t.Errorf("CharCount = %d, rune count = %d", res.CharCount, utf8.RuneCountInString(res.Text))
	}
}

func TestDecodeMarkup(t *testing.T) {
	// GBK declared via meta charset.
	html := `<html><head><meta charset="gbk"></head><body><p>中文测试</p></body></html>`
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(html))
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeMarkup(gbk)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "中文测试") {
		t.Errorf("GBK decode failed: %q", got)
	}

	// UTF-16LE BOM.
	utf16le := []byte{0xFF, 0xFE, 'h', 0, 'i', 0}
	got, err = decodeMarkup(utf16le)
	if err != nil {
		t.Fatal(err)
	}
	if got != "hi" {
		t.Errorf("UTF-16LE decode = %q, want hi", got)
	}

	// UTF-8 with BOM.
	got, err = decodeMarkup([]byte("\xEF\xBB\xBFabc"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "abc" {
		t.Errorf("UTF-8 BOM decode = %q, want abc", got)
	}
}

func buildEPUB(t *testing.T, files map[string][]byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "book.epub")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const testContainer = `<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
<rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles>
</container>`

func TestParseFallbackTitlesAndNoTOC(t *testing.T) {
	opf := `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"></metadata>
<manifest>
<item id="a" href="text/a.html" media-type="application/xhtml+xml"/>
<item id="b" href="text/b.html" media-type="application/xhtml+xml"/>
</manifest>
<spine><itemref idref="a"/><itemref idref="b"/></spine>
</package>`
	a := `<html><head><title>DocA</title></head><body><h1>第一章 起点</h1><p>内容甲</p></body></html>`
	b := `<html><head></head><body><div>内容乙</div></body></html>`
	p := buildEPUB(t, map[string][]byte{
		"META-INF/container.xml": []byte(testContainer),
		"OEBPS/content.opf":      []byte(opf),
		"OEBPS/text/a.html":      []byte(a),
		"OEBPS/text/b.html":      []byte(b),
	})
	book, err := ParseFile(p, "id")
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if book.Title != "book" {
		t.Errorf("fallback title = %q, want book (file base name)", book.Title)
	}
	if book.Author != "佚名" {
		t.Errorf("fallback author = %q", book.Author)
	}
	if len(book.Chapters) != 2 {
		t.Fatalf("chapters = %d", len(book.Chapters))
	}
	if book.Chapters[0].Title != "第一章 起点" {
		t.Errorf("chapter 0 title = %q", book.Chapters[0].Title)
	}
	if book.Chapters[1].Title != "第2章" {
		t.Errorf("chapter 1 title = %q, want 第2章", book.Chapters[1].Title)
	}
	if book.CoverPath != "" {
		t.Errorf("unexpected cover %q", book.CoverPath)
	}
}

func TestParseGBKChapter(t *testing.T) {
	opf := `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>编码之书</dc:title></metadata>
<manifest><item id="a" href="a.html" media-type="application/xhtml+xml"/></manifest>
<spine><itemref idref="a"/></spine>
</package>`
	html := `<html><head><meta charset="gbk"></head><body><h1>序章</h1><p>中文内容在此</p></body></html>`
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(html))
	if err != nil {
		t.Fatal(err)
	}
	p := buildEPUB(t, map[string][]byte{
		"META-INF/container.xml": []byte(testContainer),
		"OEBPS/content.opf":      []byte(opf),
		"OEBPS/a.html":           gbk,
	})
	book, err := ParseFile(p, "id")
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if book.Title != "编码之书" {
		t.Errorf("title = %q", book.Title)
	}
	if len(book.Chapters) != 1 {
		t.Fatalf("chapters = %d", len(book.Chapters))
	}
	if book.Chapters[0].Title != "序章" {
		t.Errorf("chapter title = %q", book.Chapters[0].Title)
	}
	if !strings.Contains(book.Chapters[0].Text, "中文内容在此") {
		t.Errorf("GBK chapter text not decoded: %q", book.Chapters[0].Text)
	}
}

func TestParseMalformedAndDRM(t *testing.T) {
	// Not a zip at all.
	bad := filepath.Join(t.TempDir(), "bad.epub")
	if err := os.WriteFile(bad, []byte("this is not an epub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseFile(bad, "id"); err == nil {
		t.Error("expected error for non-zip file")
	}

	// Zip without container.xml.
	noContainer := buildEPUB(t, map[string][]byte{"hello.txt": []byte("hi")})
	if _, err := ParseFile(noContainer, "id"); err == nil || !strings.Contains(err.Error(), "container.xml") {
		t.Errorf("expected missing container error, got %v", err)
	}

	// DRM-encrypted content is rejected.
	enc := `<?xml version="1.0"?>
<encryption xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
<EncryptedData xmlns="http://www.w3.org/2001/04/xmlenc#">
<EncryptionMethod Algorithm="http://www.w3.org/2001/04/xmlenc#aes128-cbc"/>
</EncryptedData></encryption>`
	drm := buildEPUB(t, map[string][]byte{
		"META-INF/container.xml":  []byte(testContainer),
		"META-INF/encryption.xml": []byte(enc),
		"OEBPS/content.opf":       []byte(`<package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata/><manifest/><spine/></package>`),
	})
	if _, err := ParseFile(drm, "id"); err == nil || !strings.Contains(err.Error(), "DRM") {
		t.Errorf("expected DRM error, got %v", err)
	}
}

func TestReadEntry(t *testing.T) {
	b, err := ReadEntry(fixturePath(t), "OEBPS/images/rain.jpg", MaxImageEntrySize)
	if err != nil {
		t.Fatalf("ReadEntry: %v", err)
	}
	if len(b) == 0 {
		t.Error("empty image entry")
	}
	if _, err := ReadEntry(fixturePath(t), "OEBPS/images/../../etc/passwd", MaxImageEntrySize); err == nil {
		t.Error("expected traversal entry to be rejected")
	}
	if _, err := ReadEntry(fixturePath(t), "OEBPS/nope.jpg", MaxImageEntrySize); err == nil {
		t.Error("expected missing entry error")
	}
	// Tiny limit is enforced.
	if _, err := ReadEntry(fixturePath(t), "OEBPS/images/rain.jpg", 4); err == nil {
		t.Error("expected size limit error")
	}
}

func TestReadEntryZipTraversalIgnored(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range map[string]string{"../evil.txt": "evil", "ok.txt": "ok"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, content)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "x.epub")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEntry(p, "../evil.txt", 1024); err == nil {
		t.Error("traversal zip entry should not be readable")
	}
	got, err := ReadEntry(p, "ok.txt", 1024)
	if err != nil || string(got) != "ok" {
		t.Errorf("ok.txt = %q, %v", got, err)
	}
}
