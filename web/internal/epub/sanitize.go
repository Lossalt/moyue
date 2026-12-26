package epub

import (
	"bytes"
	"html"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

// SanitizeOptions configures chapter HTML sanitization and image rewriting.
type SanitizeOptions struct {
	// BookID is embedded in rewritten image URLs.
	BookID string
	// BasePath is the zip path of the chapter document, used to resolve
	// relative image references.
	BasePath string
	// Images maps canonical zip path -> media type of allowed images.
	Images map[string]string
	// ImageLower maps lower-cased zip path -> canonical zip path.
	ImageLower map[string]string
}

// SanitizeResult is the sanitized chapter output.
type SanitizeResult struct {
	HTML         string
	Text         string
	CharCount    int
	FirstHeading string
	DocTitle     string
}

// allowedTags is the strict whitelist of tags kept in chapter HTML. All
// attributes except a rewritten img src/alt (and numeric colspan/rowspan on
// table cells) are dropped.
var allowedTags = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"blockquote": true, "div": true, "span": true, "br": true, "hr": true,
	"b": true, "strong": true, "i": true, "em": true, "u": true,
	"img": true, "ul": true, "ol": true, "li": true,
	"table": true, "thead": true, "tbody": true, "tr": true, "td": true, "th": true,
	"sup": true, "sub": true, "pre": true, "code": true,
}

// dropTags are removed together with their whole subtree.
var dropTags = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "noscript": true,
	"template": true, "iframe": true, "frame": true, "frameset": true, "object": true,
	"embed": true, "applet": true, "form": true, "input": true, "button": true,
	"select": true, "textarea": true, "link": true, "meta": true, "base": true,
	"svg": true, "math": true, "canvas": true, "audio": true, "video": true,
	"source": true, "track": true, "param": true, "map": true, "area": true,
	"datalist": true, "option": true, "optgroup": true, "progress": true, "meter": true,
	"dialog": true, "slot": true, "portal": true, "xmp": true, "plaintext": true,
	"noembed": true, "noframes": true,
}

// blockTags separate text runs with newlines in the plain-text projection.
var blockTags = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"blockquote": true, "div": true, "ul": true, "ol": true, "li": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true, "td": true, "th": true,
	"pre": true, "hr": true, "section": true, "article": true, "header": true,
	"footer": true, "aside": true, "main": true, "figure": true, "figcaption": true,
	"dd": true, "dt": true, "dl": true, "center": true, "nav": true, "address": true,
	"details": true, "summary": true, "fieldset": true, "legend": true, "caption": true,
	"colgroup": true, "col": true,
}

// SanitizeXHTML parses one chapter document and returns sanitized HTML, its
// plain-text projection (for search), rune count and title hints.
func SanitizeXHTML(raw []byte, opt SanitizeOptions) SanitizeResult {
	res := SanitizeResult{}
	doc, err := parseHTMLDocument(raw)
	if err != nil {
		return res
	}
	if t := findElement(doc, "title"); t != nil {
		res.DocTitle = normalizeDisplayText(textContent(t))
	}
	body := findElement(doc, "body")
	if body == nil {
		body = doc
	}
	res.FirstHeading = findFirstHeading(body)
	b := &sanitizer{opt: opt}
	b.walkChildren(body)
	res.HTML = strings.TrimSpace(b.out.String())
	res.Text = normalizePlainText(b.text.String())
	res.CharCount = utf8.RuneCountInString(res.Text)
	return res
}

type sanitizer struct {
	opt  SanitizeOptions
	out  strings.Builder
	text strings.Builder
}

func (b *sanitizer) walkChildren(n *htmlNode) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.walk(c)
	}
}

func (b *sanitizer) walk(n *htmlNode) {
	switch n.Type {
	case htmlTextNode:
		s := n.Data
		b.out.WriteString(html.EscapeString(s))
		b.text.WriteString(s)
	case htmlElementNode:
		b.element(n)
	case htmlDocumentNode:
		b.walkChildren(n)
	}
}

func (b *sanitizer) element(n *htmlNode) {
	tag := strings.ToLower(n.Data)
	if dropTags[tag] || isHiddenNode(n) {
		return
	}
	if tag == "img" {
		b.image(n)
		return
	}
	if allowedTags[tag] {
		if blockTags[tag] {
			b.text.WriteByte('\n')
		}
		b.out.WriteByte('<')
		b.out.WriteString(tag)
		if tag == "td" || tag == "th" {
			for _, a := range n.Attr {
				k := strings.ToLower(a.Key)
				if (k == "colspan" || k == "rowspan") && isDigits(a.Val) && len(a.Val) <= 3 {
					b.out.WriteByte(' ')
					b.out.WriteString(k)
					b.out.WriteString(`="`)
					b.out.WriteString(a.Val)
					b.out.WriteByte('"')
				}
			}
		}
		b.out.WriteByte('>')
		if tag == "br" || tag == "hr" {
			if tag == "br" {
				b.text.WriteByte('\n')
			}
			return
		}
		b.walkChildren(n)
		b.out.WriteString("</")
		b.out.WriteString(tag)
		b.out.WriteByte('>')
		if blockTags[tag] {
			b.text.WriteByte('\n')
		}
		return
	}
	// Unknown or disallowed containers (a, section, figure, ...) are
	// unwrapped: their children are kept, the tag itself is dropped.
	if blockTags[tag] {
		b.text.WriteByte('\n')
	}
	b.walkChildren(n)
	if blockTags[tag] {
		b.text.WriteByte('\n')
	}
}

func (b *sanitizer) image(n *htmlNode) {
	src := strings.TrimSpace(attrValue(n, "src"))
	low := strings.ToLower(src)
	if src == "" || strings.HasPrefix(low, "data:") {
		if d := strings.TrimSpace(attrValue(n, "data-src")); d != "" {
			src = d
		}
	}
	zp, ok := resolveImageRef(b.opt.BasePath, src, b.opt.Images, b.opt.ImageLower)
	if !ok {
		// External, data:, unknown or traversal images are dropped: they must
		// never be requested by the browser.
		return
	}
	urlStr := "api/books/" + b.opt.BookID + "/images?path=" + url.QueryEscape(zp)
	b.out.WriteString(`<img src="`)
	b.out.WriteString(html.EscapeString(urlStr))
	b.out.WriteString(`" alt="`)
	b.out.WriteString(html.EscapeString(attrValue(n, "alt")))
	b.out.WriteString(`">`)
}

// resolveImageRef resolves an image reference found in baseFile to a canonical
// image entry present in the archive. External URLs, data URIs and paths not
// in the allowed image map are rejected.
func resolveImageRef(baseFile, src string, images, imageLower map[string]string) (string, bool) {
	src = strings.TrimSpace(src)
	if src == "" {
		return "", false
	}
	u, err := url.Parse(src)
	if err != nil {
		return "", false
	}
	if u.Scheme != "" || u.Host != "" {
		return "", false
	}
	p := u.Path
	if p == "" {
		return "", false
	}
	if unescaped, err := url.PathUnescape(p); err == nil {
		p = unescaped
	}
	var zp string
	if strings.HasPrefix(p, "/") {
		zp = normalizeZipPath(p)
	} else {
		zp = normalizeZipPath(path.Join(path.Dir(baseFile), p))
	}
	if zp == "" {
		return "", false
	}
	if _, ok := images[zp]; ok {
		return zp, true
	}
	if real, ok := imageLower[strings.ToLower(zp)]; ok {
		return real, true
	}
	return "", false
}

// firstImageInHTML returns the canonical path of the first usable internal
// image referenced by an HTML document (used for guide-based covers).
func firstImageInHTML(data []byte, baseFile string, images, imageLower map[string]string) string {
	doc, err := parseHTMLDocument(data)
	if err != nil {
		return ""
	}
	img := findElement(doc, "img")
	if img == nil {
		return ""
	}
	if real, ok := resolveImageRef(baseFile, attrValue(img, "src"), images, imageLower); ok {
		return real
	}
	return ""
}

// ---------------------------------------------------------------------------
// DOM helpers
// ---------------------------------------------------------------------------

const (
	htmlDocumentNode = xhtml.DocumentNode
	htmlElementNode  = xhtml.ElementNode
	htmlTextNode     = xhtml.TextNode
)

type htmlNode = xhtml.Node

func parseHTMLDocument(data []byte) (*htmlNode, error) {
	return xhtml.Parse(bytes.NewReader(data))
}

func findElement(n *htmlNode, tag string) *htmlNode {
	if n == nil {
		return nil
	}
	if n.Type == htmlElementNode && strings.EqualFold(n.Data, tag) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findElement(c, tag); found != nil {
			return found
		}
	}
	return nil
}

func attrValue(n *htmlNode, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *htmlNode) string {
	if n == nil {
		return ""
	}
	if n.Type == htmlTextNode {
		return n.Data
	}
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(nodeText(c))
	}
	return sb.String()
}

// textContent returns the text below n, skipping script/style/template.
func textContent(n *htmlNode) string {
	if n == nil {
		return ""
	}
	if n.Type == htmlTextNode {
		return n.Data
	}
	if n.Type == htmlElementNode {
		switch strings.ToLower(n.Data) {
		case "script", "style", "template", "noscript":
			return ""
		}
	}
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(textContent(c))
	}
	return sb.String()
}

func findFirstHeading(body *htmlNode) string {
	found := ""
	var walk func(n *htmlNode)
	walk = func(n *htmlNode) {
		for c := n.FirstChild; c != nil && found == ""; c = c.NextSibling {
			if c.Type != htmlElementNode {
				continue
			}
			tag := strings.ToLower(c.Data)
			if len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6' {
				if t := normalizeDisplayText(textContent(c)); t != "" {
					found = t
					return
				}
			}
			walk(c)
		}
	}
	walk(body)
	return found
}

func isHiddenNode(n *htmlNode) bool {
	for _, a := range n.Attr {
		switch strings.ToLower(a.Key) {
		case "hidden":
			return true
		case "style":
			s := strings.ToLower(strings.ReplaceAll(a.Val, " ", ""))
			if strings.Contains(s, "display:none") || strings.Contains(s, "visibility:hidden") {
				return true
			}
		}
	}
	return false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// normalizeDisplayText collapses whitespace runs (including HTML newlines
// used for indentation) into single spaces.
func normalizeDisplayText(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.Join(strings.Fields(s), " ")
}

// normalizePlainText turns collected text into a searchable projection: one
// trimmed line per block, internal whitespace collapsed, blank lines dropped.
func normalizePlainText(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		ln = strings.Join(strings.Fields(ln), " ")
		if ln == "" {
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

var _ = unicode.IsLetter // keep unicode import available for future use
