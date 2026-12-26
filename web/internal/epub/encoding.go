package epub

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strings"
	"unicode/utf16"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/transform"
)

var xmlEncodingRe = regexp.MustCompile(`(?i)<\?xml[^>]*encoding\s*=\s*["']([^"']+)["']`)
var htmlCharsetRe = regexp.MustCompile(`(?i)<meta[^>]+charset\s*=\s*["']?\s*([a-zA-Z0-9._:-]+)`)

// decodeMarkup decodes an XHTML/XML/OPF/NCX document into a UTF-8 string.
// It understands UTF-8 (with or without BOM), UTF-16 (BOM or declared) and
// legacy single/multi-byte encodings such as GBK via the WHATWG label index.
func decodeMarkup(raw []byte) (string, error) {
	if len(raw) >= 2 {
		if raw[0] == 0xFF && raw[1] == 0xFE {
			return decodeUTF16(raw[2:], binary.LittleEndian), nil
		}
		if raw[0] == 0xFE && raw[1] == 0xFF {
			return decodeUTF16(raw[2:], binary.BigEndian), nil
		}
	}
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return string(raw[3:]), nil
	}
	label := ""
	if m := xmlEncodingRe.FindSubmatch(raw); len(m) == 2 {
		label = string(m[1])
	} else if m := htmlCharsetRe.FindSubmatch(raw); len(m) == 2 {
		label = string(m[1])
	}
	if label == "" || strings.EqualFold(label, "utf-8") || strings.EqualFold(label, "utf8") {
		return string(raw), nil
	}
	if strings.EqualFold(label, "utf-16") || strings.EqualFold(label, "utf-16le") {
		return decodeUTF16(raw, binary.LittleEndian), nil
	}
	if strings.EqualFold(label, "utf-16be") {
		return decodeUTF16(raw, binary.BigEndian), nil
	}
	enc, err := htmlindex.Get(label)
	if err != nil {
		// Unknown label: UTF-8 is the most useful fallback.
		return string(raw), nil
	}
	out, _, err := transform.Bytes(enc.NewDecoder(), raw)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func decodeUTF16(b []byte, order binary.ByteOrder) string {
	if len(b) < 2 {
		return string(b)
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, order.Uint16(b[i:i+2]))
	}
	return string(utf16.Decode(u))
}
