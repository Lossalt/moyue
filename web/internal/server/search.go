package server

import (
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// BookSearchLimit caps the results of a single-book search.
	BookSearchLimit = 100
	// GlobalSearchLimit caps the results of a library-wide search.
	GlobalSearchLimit = 80
	// snippetRunes is the approximate length of a search snippet.
	snippetRunes = 60
	// snippetBefore is how many runes of context precede the match.
	snippetBefore = 22
)

// asciiLower lowercases ASCII A-Z only, preserving the byte length of the
// string so byte offsets remain valid for the original text.
func asciiLower(s string) string {
	b := []byte(s)
	changed := false
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
			changed = true
		}
	}
	if !changed {
		return s
	}
	return string(b)
}

// snippetAt builds a whitespace-collapsed snippet of about snippetRunes runes
// around the match at byte offset byteIdx in text.
func snippetAt(text string, byteIdx int) string {
	runes := []rune(text)
	if len(runes) <= snippetRunes {
		return collapseSpaces(string(runes))
	}
	at := utf8.RuneCountInString(text[:byteIdx])
	start := at - snippetBefore
	if start < 0 {
		start = 0
	}
	end := start + snippetRunes
	if end > len(runes) {
		end = len(runes)
		start = end - snippetRunes
		if start < 0 {
			start = 0
		}
	}
	var sb strings.Builder
	if start > 0 {
		sb.WriteString("…")
	}
	sb.WriteString(string(runes[start:end]))
	if end < len(runes) {
		sb.WriteString("…")
	}
	return collapseSpaces(sb.String())
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// searchChapterText returns up to limit hits of needle in text. offset is the
// rune offset into text.
func searchChapterText(text, needleLower string, limit int) []SearchHit {
	if text == "" || needleLower == "" || limit <= 0 {
		return nil
	}
	hay := asciiLower(text)
	var hits []SearchHit
	for from := 0; len(hits) < limit; {
		i := strings.Index(hay[from:], needleLower)
		if i < 0 {
			break
		}
		pos := from + i
		hits = append(hits, SearchHit{
			Offset:  utf8.RuneCountInString(text[:pos]),
			Snippet: snippetAt(text, pos),
		})
		from = pos + len(needleLower)
		if from <= pos {
			break
		}
	}
	return hits
}

// SearchBook searches one book's chapters in order.
func (s *Store) SearchBook(id, query string, limit int) ([]SearchHit, error) {
	b := s.book(id)
	if b == nil {
		return nil, ErrNotFound
	}
	needle := asciiLower(strings.TrimSpace(query))
	if needle == "" || limit <= 0 {
		return []SearchHit{}, nil
	}
	results := make([]SearchHit, 0, 16)
	for i, ch := range b.parsed.Chapters {
		if len(results) >= limit {
			break
		}
		for _, hit := range searchChapterText(ch.Text, needle, limit-len(results)) {
			hit.Chapter = i
			hit.Title = ch.Title
			results = append(results, hit)
		}
	}
	return results, nil
}

// SearchLibrary searches every book, ordered by book title, then chapter.
func (s *Store) SearchLibrary(query string, limit int) []GlobalSearchHit {
	needle := asciiLower(strings.TrimSpace(query))
	if needle == "" || limit <= 0 {
		return []GlobalSearchHit{}
	}
	s.libMu.RLock()
	snapshot := make([]*shelfBook, 0, len(s.books))
	for _, b := range s.books {
		snapshot = append(snapshot, b)
	}
	s.libMu.RUnlock()
	sort.Slice(snapshot, func(i, j int) bool {
		ti := strings.ToLower(snapshot[i].parsed.Title)
		tj := strings.ToLower(snapshot[j].parsed.Title)
		if ti != tj {
			return ti < tj
		}
		return snapshot[i].id < snapshot[j].id
	})
	results := make([]GlobalSearchHit, 0, 16)
	for _, b := range snapshot {
		if len(results) >= limit {
			break
		}
		for i, ch := range b.parsed.Chapters {
			if len(results) >= limit {
				break
			}
			for _, hit := range searchChapterText(ch.Text, needle, limit-len(results)) {
				results = append(results, GlobalSearchHit{
					BookID:    b.id,
					BookTitle: b.parsed.Title,
					Chapter:   i,
					Title:     ch.Title,
					Snippet:   hit.Snippet,
				})
			}
		}
	}
	return results
}
