// Package epub parses EPUB 2 and EPUB 3 archives for the Moyue (墨阅) reader.
//
// It is pure Go (no cgo, no external tools) and never performs network access.
// Parsed chapters are returned as sanitized HTML plus normalized plain text
// used for full-text search.
package epub

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
)

const (
	// MaxEntries bounds the number of entries in an EPUB archive.
	MaxEntries = 10000
	// MaxTotalUncompressed bounds the total declared uncompressed size.
	MaxTotalUncompressed = 500 << 20
	// MaxImageEntrySize is the maximum size of an image entry read for a
	// single cover/image request.
	MaxImageEntrySize = 64 << 20
	// maxTextEntrySize is the maximum size of a single text entry
	// (container.xml, OPF, NCX, chapter XHTML) that will be read.
	maxTextEntrySize = 64 << 20
)

// ErrNoEntry reports that a zip entry does not exist in the archive.
var ErrNoEntry = errors.New("EPUB 中缺少该文件")

// Chapter is one readable spine item.
type Chapter struct {
	Title     string
	Level     int
	HTML      string
	Text      string
	CharCount int
}

// Book is the parsed, render-ready representation of an EPUB file.
type Book struct {
	Title          string
	Author         string
	Language       string
	CoverPath      string // canonical zip path of the cover image, "" if none
	CoverMediaType string
	Chapters       []Chapter
	// Images maps canonical zip path -> media type for every image entry in
	// the archive that may be served through the image endpoint.
	Images map[string]string
	// ImageLower maps lower-cased path -> canonical path for case-insensitive
	// lookups.
	ImageLower map[string]string
}

// ---------------------------------------------------------------------------
// Archive access
// ---------------------------------------------------------------------------

type archive struct {
	zr    *zip.ReadCloser
	files map[string]*zip.File
	lower map[string]string
}

func openArchive(name string) (*archive, error) {
	zr, err := zip.OpenReader(name)
	if err != nil {
		if errors.Is(err, zip.ErrFormat) {
			return nil, errors.New("不是有效的 EPUB 文件（ZIP 格式错误）")
		}
		return nil, fmt.Errorf("无法打开 EPUB 文件: %w", err)
	}
	if len(zr.File) > MaxEntries {
		zr.Close()
		return nil, fmt.Errorf("EPUB 包含过多文件（超过 %d 个），已拒绝读取", MaxEntries)
	}
	a := &archive{
		zr:    zr,
		files: make(map[string]*zip.File, len(zr.File)),
		lower: make(map[string]string, len(zr.File)),
	}
	var total uint64
	for _, f := range zr.File {
		p := normalizeZipPath(f.Name)
		if p == "" || strings.HasSuffix(f.Name, "/") || strings.HasSuffix(p, "/") {
			continue
		}
		total += f.UncompressedSize64
		if _, dup := a.files[p]; dup {
			continue // first entry wins
		}
		a.files[p] = f
		a.lower[strings.ToLower(p)] = p
	}
	if total > MaxTotalUncompressed {
		zr.Close()
		return nil, errors.New("EPUB 解压后体积过大（超过 500MB），已拒绝读取")
	}
	return a, nil
}

func (a *archive) Close() error {
	if a == nil || a.zr == nil {
		return nil
	}
	return a.zr.Close()
}

// normalizeZipPath turns a raw zip entry / href path into a clean, slash
// separated path. It returns "" for paths that are absolute or escape the
// archive root.
func normalizeZipPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	if strings.ContainsRune(p, 0) {
		return ""
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return ""
	}
	return p
}

func (a *archive) find(name string) (*zip.File, string, bool) {
	name = normalizeZipPath(name)
	if name == "" {
		return nil, "", false
	}
	if f, ok := a.files[name]; ok {
		return f, name, true
	}
	if real, ok := a.lower[strings.ToLower(name)]; ok {
		return a.files[real], real, true
	}
	return nil, "", false
}

func (a *archive) read(name string, limit int64) ([]byte, error) {
	f, real, ok := a.find(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoEntry, name)
	}
	if f.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("EPUB 内文件 %s 过大", real)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("无法读取 EPUB 内文件 %s: %w", real, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("无法读取 EPUB 内文件 %s: %w", real, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("EPUB 内文件 %s 过大", real)
	}
	return data, nil
}

// ReadEntry reads one zip entry from an EPUB file on disk. limit bounds the
// number of bytes read. It enforces the same archive safety limits as the
// parser. Use errors.Is(err, ErrNoEntry) to distinguish a missing entry.
func ReadEntry(epubPath, entry string, limit int64) ([]byte, error) {
	a, err := openArchive(epubPath)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	return a.read(strings.TrimPrefix(entry, "/"), limit)
}

// ---------------------------------------------------------------------------
// OPF / NCX / navigation
// ---------------------------------------------------------------------------

type opfPackage struct {
	Metadata struct {
		Title    string    `xml:"title"`
		Creators []string  `xml:"creator"`
		Language string    `xml:"language"`
		Meta     []opfMeta `xml:"meta"`
	} `xml:"metadata"`
	Guide struct {
		References []opfGuideRef `xml:"reference"`
	} `xml:"guide"`
	Manifest struct {
		Items []opfItem `xml:"item"`
	} `xml:"manifest"`
	Spine struct {
		Toc  string   `xml:"toc,attr"`
		Refs []opfRef `xml:"itemref"`
	} `xml:"spine"`
}

type opfItem struct {
	ID         string `xml:"id,attr"`
	Href       string `xml:"href,attr"`
	MediaType  string `xml:"media-type,attr"`
	Properties string `xml:"properties,attr"`
}

type opfRef struct {
	IDRef  string `xml:"idref,attr"`
	Linear string `xml:"linear,attr"`
}

type opfMeta struct {
	Name    string `xml:"name,attr"`
	Content string `xml:"content,attr"`
}

type opfGuideRef struct {
	Type string `xml:"type,attr"`
	Href string `xml:"href,attr"`
}

type tocItem struct {
	Title string
	Href  string
	Level int
}

func newXMLDecoder(data []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity
	return dec
}

// sanitizeXML rewrites a few named HTML entities that commonly appear in
// hand-written OPF/NCX files into numeric references.
func sanitizeXML(s string) string {
	repl := strings.NewReplacer(
		"&nbsp;", "&#160;",
		"&mdash;", "&#8212;",
		"&ndash;", "&#8211;",
		"&hellip;", "&#8230;",
		"&ldquo;", "&#8220;",
		"&rdquo;", "&#8221;",
		"&lsquo;", "&#8216;",
		"&rsquo;", "&#8217;",
		"&middot;", "&#183;",
		"&bull;", "&#8226;",
		"&copy;", "&#169;",
		"&reg;", "&#174;",
		"&trade;", "&#8482;",
	)
	return repl.Replace(s)
}

func parseContainer(data []byte) (string, error) {
	var c struct {
		Rootfiles []struct {
			FullPath string `xml:"full-path,attr"`
		} `xml:"rootfiles>rootfile"`
	}
	if err := newXMLDecoder([]byte(sanitizeXML(string(data)))).Decode(&c); err != nil {
		return "", fmt.Errorf("container.xml 格式错误: %w", err)
	}
	if len(c.Rootfiles) == 0 || strings.TrimSpace(c.Rootfiles[0].FullPath) == "" {
		return "", errors.New("EPUB 缺少 OPF 文件声明")
	}
	p := normalizeZipPath(c.Rootfiles[0].FullPath)
	if p == "" {
		return "", errors.New("EPUB 的 OPF 路径无效")
	}
	return p, nil
}

func parseOPF(data []byte) (*opfPackage, error) {
	var p opfPackage
	if err := newXMLDecoder([]byte(sanitizeXML(string(data)))).Decode(&p); err != nil {
		return nil, fmt.Errorf("OPF 格式错误: %w", err)
	}
	return &p, nil
}

// resolvePath resolves an href found in baseFile to a canonical zip path.
// Fragments are dropped because chapters are addressed at file granularity.
// External URLs (with a scheme or host) resolve to "".
func resolvePath(baseFile, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	if i := strings.IndexByte(href, '#'); i >= 0 {
		href = href[:i]
	}
	if href == "" {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		// Not a valid URL reference; treat it as a raw relative path.
		if unescaped, e := url.PathUnescape(href); e == nil {
			href = unescaped
		}
		return normalizeZipPath(path.Join(path.Dir(baseFile), href))
	}
	if u.Scheme != "" || u.Host != "" {
		return ""
	}
	p := u.Path
	if p == "" {
		return ""
	}
	if unescaped, e := url.PathUnescape(p); e == nil {
		p = unescaped
	}
	// A leading slash is an absolute-path reference inside the container.
	if strings.HasPrefix(p, "/") {
		return normalizeZipPath(p)
	}
	return normalizeZipPath(path.Join(path.Dir(baseFile), p))
}

// ---------------------------------------------------------------------------
// Navigation (EPUB 3 nav / EPUB 2 NCX)
// ---------------------------------------------------------------------------

type ncxPoint struct {
	NavLabel struct {
		Text string `xml:"text"`
	} `xml:"navLabel"`
	Content struct {
		Src string `xml:"src,attr"`
	} `xml:"content"`
	Points []ncxPoint `xml:"navPoint"`
}

func parseNCX(data []byte, ncxPath string) []tocItem {
	var ncx struct {
		NavMap struct {
			Points []ncxPoint `xml:"navPoint"`
		} `xml:"navMap"`
	}
	if err := newXMLDecoder([]byte(sanitizeXML(string(data)))).Decode(&ncx); err != nil {
		return nil
	}
	var out []tocItem
	var walk func(points []ncxPoint, level int)
	walk = func(points []ncxPoint, level int) {
		for _, p := range points {
			title := normalizeDisplayText(p.NavLabel.Text)
			href := resolvePath(ncxPath, p.Content.Src)
			if title != "" && href != "" {
				out = append(out, tocItem{Title: title, Href: href, Level: level})
			}
			walk(p.Points, level+1)
		}
	}
	walk(ncx.NavMap.Points, 0)
	return out
}

func parseNav(data []byte, navPath string) []tocItem {
	doc, err := parseHTMLDocument(data)
	if err != nil {
		return nil
	}
	body := findElement(doc, "body")
	if body == nil {
		body = doc
	}
	var tocNav, firstNav *htmlNode
	var find func(n *htmlNode)
	find = func(n *htmlNode) {
		if n.Type == htmlElementNode && strings.EqualFold(n.Data, "nav") {
			if firstNav == nil {
				firstNav = n
			}
			typ := strings.ToLower(attrValue(n, "epub:type") + " " + attrValue(n, "type") + " " + attrValue(n, "role"))
			if strings.Contains(typ, "toc") && tocNav == nil {
				tocNav = n
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(body)
	nav := tocNav
	if nav == nil {
		nav = firstNav
	}
	if nav == nil {
		return nil
	}
	var out []tocItem
	var walk func(n *htmlNode, depth int)
	walk = func(n *htmlNode, depth int) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != htmlElementNode {
				continue
			}
			switch strings.ToLower(c.Data) {
			case "a":
				href := attrValue(c, "href")
				title := normalizeDisplayText(nodeText(c))
				if href != "" && title != "" {
					if resolved := resolvePath(navPath, href); resolved != "" {
						level := depth - 1
						if level < 0 {
							level = 0
						}
						out = append(out, tocItem{Title: title, Href: resolved, Level: level})
					}
				}
			case "ol", "ul":
				walk(c, depth+1)
			default:
				walk(c, depth)
			}
		}
	}
	walk(nav, 0)
	return out
}

// ---------------------------------------------------------------------------
// EPUB parsing
// ---------------------------------------------------------------------------

// checkEncrypted rejects books whose text is protected by DRM. Font
// obfuscation (the two standard algorithms) is harmless for this reader
// because EPUB fonts are not used, so those entries are tolerated.
func checkEncrypted(a *archive) error {
	raw, err := a.read("META-INF/encryption.xml", 1<<20)
	if err != nil {
		return nil
	}
	var enc struct {
		Data []struct {
			Methods []struct {
				Algorithm string `xml:"Algorithm,attr"`
			} `xml:"EncryptionMethod"`
		} `xml:"EncryptedData"`
	}
	if err := newXMLDecoder([]byte(sanitizeXML(string(raw)))).Decode(&enc); err != nil {
		if strings.Contains(strings.ToLower(string(raw)), "encrypteddata") {
			return errors.New("这本 EPUB 含有加密/DRM 内容，暂不支持")
		}
		return nil
	}
	for _, d := range enc.Data {
		if len(d.Methods) == 0 {
			return errors.New("这本 EPUB 含有加密/DRM 内容，暂不支持")
		}
		for _, m := range d.Methods {
			alg := strings.ToLower(strings.TrimSpace(m.Algorithm))
			switch alg {
			case "http://www.idpf.org/2008/embedding", "http://ns.adobe.com/pdf/enc#rc":
				// Font obfuscation only; text is readable.
			default:
				return errors.New("这本 EPUB 含有加密/DRM 内容，暂不支持")
			}
		}
	}
	return nil
}

// ParseFile parses an EPUB file. bookID is embedded in the rewritten image
// URLs (api/books/<bookID>/images?path=...).
func ParseFile(name, bookID string) (*Book, error) {
	a, err := openArchive(name)
	if err != nil {
		return nil, err
	}
	defer a.Close()

	if err := checkEncrypted(a); err != nil {
		return nil, err
	}

	containerRaw, err := a.read("META-INF/container.xml", 1<<20)
	if err != nil {
		return nil, errors.New("EPUB 缺少 META-INF/container.xml")
	}
	containerText, err := decodeMarkup(containerRaw)
	if err != nil {
		return nil, fmt.Errorf("无法解码 container.xml: %w", err)
	}
	opfPath, err := parseContainer([]byte(containerText))
	if err != nil {
		return nil, err
	}
	opfRaw, err := a.read(opfPath, maxTextEntrySize)
	if err != nil {
		return nil, fmt.Errorf("EPUB 缺少 OPF 文件 %s", opfPath)
	}
	opfText, err := decodeMarkup(opfRaw)
	if err != nil {
		return nil, fmt.Errorf("无法解码 OPF: %w", err)
	}
	opf, err := parseOPF([]byte(opfText))
	if err != nil {
		return nil, err
	}
	if len(opf.Spine.Refs) == 0 {
		return nil, errors.New("EPUB 没有可阅读的章节（spine 为空）")
	}

	items := make(map[string]opfItem, len(opf.Manifest.Items))
	mediaByHref := make(map[string]string, len(opf.Manifest.Items))
	var resolvedItems []opfItem
	var navHref, ncxHref string
	for _, raw := range opf.Manifest.Items {
		href := resolvePath(opfPath, raw.Href)
		if href == "" {
			continue
		}
		it := raw
		it.Href = href
		items[it.ID] = it
		resolvedItems = append(resolvedItems, it)
		if mt, ok := mediaByHref[href]; !ok || mt == "" {
			mediaByHref[href] = it.MediaType
		}
		props := strings.ToLower(it.Properties)
		if strings.Contains(props, "nav") && navHref == "" {
			navHref = href
		}
		media := strings.ToLower(strings.TrimSpace(it.MediaType))
		if (media == "application/x-dtbncx+xml" || strings.HasSuffix(strings.ToLower(href), ".ncx")) && ncxHref == "" {
			ncxHref = href
		}
	}

	// Every image entry in the archive can be served by the image endpoint.
	images := make(map[string]string)
	imageLower := make(map[string]string)
	for p := range a.files {
		if !isImagePath(p) {
			continue
		}
		media := mediaTypeForImage(p, mediaByHref[p])
		images[p] = media
		imageLower[strings.ToLower(p)] = p
	}
	canonicalImage := func(href string) (string, bool) {
		href = normalizeZipPath(href)
		if href == "" {
			return "", false
		}
		if real, ok := imageLower[strings.ToLower(href)]; ok {
			return real, true
		}
		return "", false
	}

	// Table of contents: EPUB 3 nav first, then EPUB 2 NCX.
	var toc []tocItem
	if navHref != "" {
		if raw, err := a.read(navHref, maxTextEntrySize); err == nil {
			if s, err := decodeMarkup(raw); err == nil {
				toc = parseNav([]byte(s), navHref)
			}
		}
	}
	if len(toc) == 0 {
		ncx := ncxHref
		if opf.Spine.Toc != "" {
			if it, ok := items[opf.Spine.Toc]; ok && it.Href != "" {
				ncx = it.Href
			}
		}
		if ncx != "" {
			if raw, err := a.read(ncx, maxTextEntrySize); err == nil {
				if s, err := decodeMarkup(raw); err == nil {
					toc = parseNCX([]byte(s), ncx)
				}
			}
		}
	}
	tocByLower := make(map[string]tocItem, len(toc))
	for _, t := range toc {
		if t.Href == "" {
			continue
		}
		key := strings.ToLower(t.Href)
		if _, ok := tocByLower[key]; !ok {
			tocByLower[key] = t
		}
	}

	// Cover image: EPUB 2 <meta name="cover">, EPUB 3 cover-image property,
	// then the guide's cover reference (which may point at an XHTML page).
	coverHref := ""
	for _, m := range opf.Metadata.Meta {
		if !strings.EqualFold(strings.TrimSpace(m.Name), "cover") {
			continue
		}
		if it, ok := items[strings.TrimSpace(m.Content)]; ok && isImagePath(it.Href) {
			if real, ok := canonicalImage(it.Href); ok {
				coverHref = real
				break
			}
		}
	}
	if coverHref == "" {
		for _, it := range resolvedItems {
			if strings.Contains(strings.ToLower(it.Properties), "cover-image") && isImagePath(it.Href) {
				if real, ok := canonicalImage(it.Href); ok {
					coverHref = real
					break
				}
			}
		}
	}
	if coverHref == "" {
		for _, ref := range opf.Guide.References {
			if !strings.Contains(strings.ToLower(ref.Type), "cover") {
				continue
			}
			href := resolvePath(opfPath, ref.Href)
			if href == "" {
				continue
			}
			if isImagePath(href) {
				if real, ok := canonicalImage(href); ok {
					coverHref = real
					break
				}
			}
			if raw, err := a.read(href, maxTextEntrySize); err == nil {
				if s, err := decodeMarkup(raw); err == nil {
					if img := firstImageInHTML([]byte(s), href, images, imageLower); img != "" {
						coverHref = img
						break
					}
				}
			}
		}
	}

	book := &Book{
		Title:      normalizeDisplayText(opf.Metadata.Title),
		Author:     normalizeDisplayText(strings.Join(opf.Metadata.Creators, "、")),
		Language:   strings.TrimSpace(opf.Metadata.Language),
		CoverPath:  coverHref,
		Images:     images,
		ImageLower: imageLower,
	}
	if book.Title == "" {
		book.Title = strings.TrimSuffix(path.Base(strings.ReplaceAll(name, "\\", "/")), path.Ext(name))
	}
	if book.Title == "" {
		book.Title = "未命名"
	}
	if book.Author == "" {
		book.Author = "佚名"
	}
	if book.CoverPath != "" {
		book.CoverMediaType = images[book.CoverPath]
	}

	buildChapters := func(includeNonLinear bool) []Chapter {
		chapters := make([]Chapter, 0, len(opf.Spine.Refs))
		seen := make(map[string]bool, len(opf.Spine.Refs))
		for _, ref := range opf.Spine.Refs {
			it, ok := items[strings.TrimSpace(ref.IDRef)]
			if !ok || it.Href == "" {
				continue
			}
			if strings.Contains(strings.ToLower(it.Properties), "nav") {
				continue
			}
			if !includeNonLinear && strings.EqualFold(strings.TrimSpace(ref.Linear), "no") {
				continue
			}
			key := strings.ToLower(it.Href)
			if seen[key] {
				continue
			}
			seen[key] = true

			var res SanitizeResult
			if raw, err := a.read(it.Href, maxTextEntrySize); err == nil {
				if text, err := decodeMarkup(raw); err == nil {
					res = SanitizeXHTML([]byte(text), SanitizeOptions{
						BookID:     bookID,
						BasePath:   it.Href,
						Images:     images,
						ImageLower: imageLower,
					})
				}
			}
			no := len(chapters) + 1
			title := ""
			level := 0
			if t, ok := tocByLower[key]; ok {
				title = strings.TrimSpace(t.Title)
				level = t.Level
			}
			if title == "" {
				title = res.FirstHeading
			}
			if title == "" {
				title = res.DocTitle
			}
			if title == "" {
				title = fmt.Sprintf("第%d章", no)
			}
			chapters = append(chapters, Chapter{
				Title:     title,
				Level:     level,
				HTML:      res.HTML,
				Text:      res.Text,
				CharCount: res.CharCount,
			})
		}
		return chapters
	}

	chapters := buildChapters(false)
	if len(chapters) == 0 {
		// Some books mark every spine item linear="no"; fall back to keeping
		// those rather than reporting an empty book.
		chapters = buildChapters(true)
	}
	if len(chapters) == 0 {
		return nil, errors.New("EPUB 没有可阅读的章节")
	}
	book.Chapters = chapters
	return book, nil
}

// ---------------------------------------------------------------------------
// Small helpers shared with the sanitizer
// ---------------------------------------------------------------------------

func isImagePath(href string) bool {
	switch strings.ToLower(path.Ext(href)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".avif", ".svg":
		return true
	}
	return false
}

func mediaTypeForImage(href, declared string) string {
	declared = strings.ToLower(strings.TrimSpace(declared))
	if strings.HasPrefix(declared, "image/") {
		return declared
	}
	switch strings.ToLower(path.Ext(href)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".avif":
		return "image/avif"
	case ".svg":
		return "image/svg+xml"
	}
	return "application/octet-stream"
}
