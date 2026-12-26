// Package server implements the Moyue (墨阅) HTTP backend: a JSON API over a
// library of EPUB files on disk, per-user reading progress and settings, and
// the embedded single-page frontend.
package server

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"

	"moyue-web/internal/epub"
)

// Version is reported by the health endpoint and by the build.
const Version = "1.0.0"

// MaxUploadBytes is the maximum accepted size of a single uploaded EPUB.
const MaxUploadBytes = 300 << 20

// Sentinel errors mapped to HTTP statuses by the handlers.
var (
	ErrNotFound        = errors.New("书籍不存在")
	ErrChapterNotFound = errors.New("章节不存在")
	ErrImageNotFound   = errors.New("图片不存在")
	ErrCoverNotFound   = errors.New("没有封面")
	ErrUnsupportedFile = errors.New("只支持 .epub 文件")
	ErrTooLarge        = errors.New("文件超过 300MB 上限")
	ErrInvalidEPUB     = errors.New("EPUB 文件无效或已损坏")
	ErrBadSettings     = errors.New("设置无效")
	ErrBadProgress     = errors.New("进度数据无效")
	ErrStorage         = errors.New("存储操作失败")
)

// Progress is one user's reading position in one book.
type Progress struct {
	Chapter int     `json:"chapter"`
	Scroll  float64 `json:"scroll"`
	Percent float64 `json:"percent"`
}

// Settings are the reader preferences for one user.
type Settings struct {
	Theme string  `json:"theme"`
	Font  string  `json:"font"`
	Size  int     `json:"size"`
	Line  float64 `json:"line"`
}

// DefaultSettings returns the settings used until a user saves their own.
func DefaultSettings() Settings {
	return Settings{Theme: "paper", Font: "serif", Size: 19, Line: 1.5}
}

// Book is the library/book-detail representation of one EPUB.
type Book struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Author       string   `json:"author"`
	Cover        string   `json:"cover"`
	ChapterCount int      `json:"chapterCount"`
	Progress     Progress `json:"progress"`
	UpdatedAt    int64    `json:"updatedAt"`
}

// ChapterInfo is one table-of-contents entry.
type ChapterInfo struct {
	Index int    `json:"index"`
	Title string `json:"title"`
	Level int    `json:"level"`
}

// ChapterPage is the chapter detail payload.
type ChapterPage struct {
	Index     int    `json:"index"`
	Title     string `json:"title"`
	HTML      string `json:"html"`
	Prev      int    `json:"prev"`
	Next      int    `json:"next"`
	CharCount int    `json:"charCount"`
}

// SearchHit is one search result within a book.
type SearchHit struct {
	Chapter int    `json:"chapter"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
	Offset  int    `json:"offset"`
}

// GlobalSearchHit is one search result in the library-wide search.
type GlobalSearchHit struct {
	BookID    string `json:"bookId"`
	BookTitle string `json:"bookTitle"`
	Chapter   int    `json:"chapter"`
	Title     string `json:"title"`
	Snippet   string `json:"snippet"`
}

// shelfBook is the internal, cached representation of a library entry.
type shelfBook struct {
	id      string
	relPath string
	absPath string
	size    int64
	modTime int64
	parsed  *epub.Book
}

type userState struct {
	progress map[string]Progress
	settings *Settings
}

// Store owns the EPUB library and per-user data. It is safe for concurrent use.
type Store struct {
	dataDir    string
	libraryDir string
	logger     *log.Logger

	// scanMu serializes scans, imports and deletes so the library index and
	// the files on disk stay consistent.
	scanMu sync.Mutex

	libMu sync.RWMutex
	books map[string]*shelfBook

	userMu sync.Mutex
	users  map[string]*userState
}

// NewStore prepares the data and library directories, loads per-user lazily
// and performs the initial library scan.
func NewStore(dataDir, libraryDir string, logger *log.Logger) (*Store, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	if err := os.MkdirAll(libraryDir, 0o755); err != nil {
		return nil, fmt.Errorf("无法创建书库目录 %s: %w", libraryDir, err)
	}
	// The data directory holds per-user state; failing to create it must not
	// prevent reading the library, so it is best effort here.
	if err := os.MkdirAll(filepath.Join(dataDir, "users"), 0o755); err != nil {
		logger.Printf("警告：无法创建数据目录 %s: %v", dataDir, err)
	}
	s := &Store{
		dataDir:    dataDir,
		libraryDir: libraryDir,
		logger:     logger,
		books:      make(map[string]*shelfBook),
		users:      make(map[string]*userState),
	}
	if err := s.Scan(); err != nil {
		return nil, err
	}
	return s, nil
}

// LibraryDir returns the directory the store serves EPUB files from.
func (s *Store) LibraryDir() string { return s.libraryDir }

// DataDir returns the persistent data directory.
func (s *Store) DataDir() string { return s.dataDir }

func bookIDFor(relPath string) string {
	sum := sha1.Sum([]byte(filepath.ToSlash(relPath)))
	return hex.EncodeToString(sum[:])[:12]
}

// Scan re-reads the library directory, reusing cached parse results for files
// whose path, size and modification time are unchanged. Files that fail to
// parse are logged and skipped.
func (s *Store) Scan() error {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	return s.scanLocked()
}

func (s *Store) scanLocked() error {
	entries, err := os.ReadDir(s.libraryDir)
	if err != nil {
		s.logger.Printf("无法读取书库目录 %s: %v", s.libraryDir, err)
		return fmt.Errorf("无法读取书库目录: %w", err)
	}
	s.libMu.RLock()
	old := make(map[string]*shelfBook, len(s.books))
	for k, v := range s.books {
		old[k] = v
	}
	s.libMu.RUnlock()

	next := make(map[string]*shelfBook)
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".epub") {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(s.libraryDir, name)
		id := bookIDFor(name)
		if prev, ok := old[id]; ok && prev.relPath == name && prev.size == info.Size() && prev.modTime == info.ModTime().UnixNano() && prev.parsed != nil {
			next[id] = prev
			continue
		}
		parsed, err := epub.ParseFile(full, id)
		if err != nil {
			s.logger.Printf("跳过无法解析的 EPUB %s: %v", name, err)
			continue
		}
		next[id] = &shelfBook{
			id:      id,
			relPath: name,
			absPath: full,
			size:    info.Size(),
			modTime: info.ModTime().UnixNano(),
			parsed:  parsed,
		}
	}
	s.libMu.Lock()
	s.books = next
	s.libMu.Unlock()
	return nil
}

// Exists reports whether a book id is present in the library index.
func (s *Store) Exists(id string) bool { return s.book(id) != nil }

func (s *Store) book(id string) *shelfBook {
	s.libMu.RLock()
	defer s.libMu.RUnlock()
	return s.books[id]
}

func (s *Store) bookToDTO(b *shelfBook, p Progress) Book {
	cover := ""
	if b.parsed.CoverPath != "" {
		cover = "api/books/" + b.id + "/cover"
	}
	return Book{
		ID:           b.id,
		Title:        b.parsed.Title,
		Author:       b.parsed.Author,
		Cover:        cover,
		ChapterCount: len(b.parsed.Chapters),
		Progress:     p,
		UpdatedAt:    b.modTime / 1_000_000_000,
	}
}

// List returns the whole library with the given user's progress.
func (s *Store) List(uid string) []Book {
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
	prog := s.userProgressSnapshot(uid)
	out := make([]Book, 0, len(snapshot))
	for _, b := range snapshot {
		out = append(out, s.bookToDTO(b, prog[b.id]))
	}
	return out
}

// Get returns the book view, its chapter list and the user's progress.
func (s *Store) Get(uid, id string) (Book, []ChapterInfo, Progress, error) {
	b := s.book(id)
	if b == nil {
		return Book{}, nil, Progress{}, ErrNotFound
	}
	chapters := make([]ChapterInfo, 0, len(b.parsed.Chapters))
	for i, ch := range b.parsed.Chapters {
		chapters = append(chapters, ChapterInfo{Index: i, Title: ch.Title, Level: ch.Level})
	}
	p := s.GetProgress(uid, id)
	view := s.bookToDTO(b, p)
	return view, chapters, p, nil
}

// Chapter returns the sanitized chapter page for index n.
func (s *Store) Chapter(id string, n int) (ChapterPage, error) {
	b := s.book(id)
	if b == nil {
		return ChapterPage{}, ErrNotFound
	}
	chapters := b.parsed.Chapters
	if n < 0 || n >= len(chapters) {
		return ChapterPage{}, ErrChapterNotFound
	}
	ch := chapters[n]
	prev, next := -1, -1
	if n > 0 {
		prev = n - 1
	}
	if n < len(chapters)-1 {
		next = n + 1
	}
	return ChapterPage{
		Index:     n,
		Title:     ch.Title,
		HTML:      ch.HTML,
		Prev:      prev,
		Next:      next,
		CharCount: ch.CharCount,
	}, nil
}

// cleanZipPath canonicalizes a requested zip entry path and rejects traversal,
// absolute paths, backslashes and NUL bytes.
func cleanZipPath(p string) (string, bool) {
	if p == "" || strings.ContainsRune(p, 0) || strings.Contains(p, "\\") || strings.HasPrefix(p, "/") {
		return "", false
	}
	parts := strings.Split(p, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return p, true
}

// Cover returns the cover image bytes and media type of a book.
func (s *Store) Cover(id string) ([]byte, string, error) {
	b := s.book(id)
	if b == nil {
		return nil, "", ErrNotFound
	}
	if b.parsed.CoverPath == "" {
		return nil, "", ErrCoverNotFound
	}
	data, err := epub.ReadEntry(b.absPath, b.parsed.CoverPath, epub.MaxImageEntrySize)
	if err != nil {
		if errors.Is(err, epub.ErrNoEntry) {
			return nil, "", ErrCoverNotFound
		}
		return nil, "", fmt.Errorf("%w: %v", ErrStorage, err)
	}
	mt := b.parsed.CoverMediaType
	if mt == "" {
		mt = "application/octet-stream"
	}
	return data, mt, nil
}

// Image returns an image entry of a book. Only image entries registered in the
// book's parse result are served.
func (s *Store) Image(id, path string) ([]byte, string, error) {
	b := s.book(id)
	if b == nil {
		return nil, "", ErrNotFound
	}
	clean, ok := cleanZipPath(path)
	if !ok {
		return nil, "", ErrImageNotFound
	}
	real := ""
	if _, ok := b.parsed.Images[clean]; ok {
		real = clean
	}
	if real == "" {
		if r, ok := b.parsed.ImageLower[strings.ToLower(clean)]; ok {
			real = r
		}
	}
	if real == "" {
		return nil, "", ErrImageNotFound
	}
	mt := b.parsed.Images[real]
	if mt == "" {
		return nil, "", ErrImageNotFound
	}
	data, err := epub.ReadEntry(b.absPath, real, epub.MaxImageEntrySize)
	if err != nil {
		if errors.Is(err, epub.ErrNoEntry) {
			return nil, "", ErrImageNotFound
		}
		return nil, "", fmt.Errorf("%w: %v", ErrStorage, err)
	}
	return data, mt, nil
}

// sanitizeUploadName produces a safe flat file name ending in ".epub". It
// strips directories and control characters, keeps letters/digits and a few
// punctuation marks, and falls back to "book.epub" when nothing is left.
func sanitizeUploadName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	name = name[strings.LastIndexByte(name, '/')+1:]
	name = strings.Map(func(r rune) rune {
		if r == 0 || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	ext := filepath.Ext(name)
	if !strings.EqualFold(ext, ".epub") {
		return "", ErrUnsupportedFile
	}
	stem := strings.TrimSuffix(name, ext)
	stem = strings.TrimLeft(stem, ".")
	var sb strings.Builder
	for _, r := range stem {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			sb.WriteRune(r)
		case strings.ContainsRune("-_. ()[]【】《》·&+", r):
			sb.WriteRune(r)
		case unicode.IsSpace(r):
			sb.WriteRune(' ')
		default:
			sb.WriteRune('_')
		}
	}
	stem = strings.Join(strings.Fields(sb.String()), " ")
	stem = strings.Trim(stem, ". ")
	if n := []rune(stem); len(n) > 80 {
		stem = strings.TrimRight(string(n[:80]), ". ")
	}
	if stem == "" {
		stem = "book"
	}
	return stem + ".epub", nil
}

// Import streams one uploaded EPUB into the library and parses it. The file is
// written under a unique name (suffix -2, -3, ... on conflict) and never
// overwrites an existing book.
func (s *Store) Import(origName string, r io.Reader) (Book, error) {
	base, err := sanitizeUploadName(origName)
	if err != nil {
		return Book{}, err
	}
	if err := os.MkdirAll(s.libraryDir, 0o755); err != nil {
		return Book{}, fmt.Errorf("%w: %v", ErrStorage, err)
	}
	stem := strings.TrimSuffix(base, ".epub")
	var (
		file    *os.File
		final   string
		full    string
		created bool
	)
	for i := 1; i <= 10000; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d.epub", stem, i)
		}
		p := filepath.Join(s.libraryDir, name)
		fh, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return Book{}, fmt.Errorf("%w: %v", ErrStorage, err)
		}
		file, final, full, created = fh, name, p, true
		break
	}
	if !created {
		return Book{}, fmt.Errorf("%w: 同名文件过多", ErrStorage)
	}
	remove := func() {
		_ = os.Remove(full)
	}
	lr := io.LimitReader(r, MaxUploadBytes+1)
	n, err := io.Copy(file, lr)
	if err != nil {
		file.Close()
		remove()
		return Book{}, fmt.Errorf("%w: %w", ErrStorage, err)
	}
	if n > MaxUploadBytes {
		file.Close()
		remove()
		return Book{}, ErrTooLarge
	}
	if n == 0 {
		file.Close()
		remove()
		return Book{}, fmt.Errorf("%w: 文件为空", ErrUnsupportedFile)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		remove()
		return Book{}, fmt.Errorf("%w: %v", ErrStorage, err)
	}
	if err := file.Close(); err != nil {
		remove()
		return Book{}, fmt.Errorf("%w: %v", ErrStorage, err)
	}

	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	id := bookIDFor(final)
	parsed, err := epub.ParseFile(full, id)
	if err != nil {
		remove()
		return Book{}, fmt.Errorf("%w: %v", ErrInvalidEPUB, err)
	}
	info, err := os.Stat(full)
	if err != nil {
		remove()
		return Book{}, fmt.Errorf("%w: %v", ErrStorage, err)
	}
	sb := &shelfBook{
		id:      id,
		relPath: final,
		absPath: full,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		parsed:  parsed,
	}
	s.libMu.Lock()
	s.books[id] = sb
	s.libMu.Unlock()
	return s.bookToDTO(sb, Progress{}), nil
}

// Delete removes a book's EPUB file, drops it from the index and deletes the
// book's reading progress for every user.
func (s *Store) Delete(id string) error {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	s.libMu.RLock()
	b := s.books[id]
	s.libMu.RUnlock()
	if b == nil {
		return ErrNotFound
	}
	if err := os.Remove(b.absPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%w: %v", ErrStorage, err)
	}
	s.libMu.Lock()
	delete(s.books, id)
	s.libMu.Unlock()
	s.forgetProgress(id)
	return nil
}

// ---------------------------------------------------------------------------
// Per-user state
// ---------------------------------------------------------------------------

func (s *Store) userDir(uid string) string {
	return filepath.Join(s.dataDir, "users", uid)
}

// stateLocked returns the user's state, loading it from disk on first use.
// Caller must hold userMu.
func (s *Store) stateLocked(uid string) *userState {
	if st, ok := s.users[uid]; ok {
		return st
	}
	st := &userState{progress: make(map[string]Progress)}
	dir := s.userDir(uid)
	if raw, err := os.ReadFile(filepath.Join(dir, "progress.json")); err == nil {
		var m map[string]Progress
		if err := json.Unmarshal(raw, &m); err == nil && m != nil {
			st.progress = m
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "settings.json")); err == nil {
		var cfg Settings
		if err := json.Unmarshal(raw, &cfg); err == nil && validateSettings(cfg) == nil {
			st.settings = &cfg
		}
	}
	s.users[uid] = st
	return st
}

func (s *Store) saveProgressLocked(uid string, st *userState) error {
	data, err := json.MarshalIndent(st.progress, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.userDir(uid), "progress.json"), data)
}

func (s *Store) saveSettingsLocked(uid string, cfg *Settings) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.userDir(uid), "settings.json"), data)
}

func (s *Store) userProgressSnapshot(uid string) map[string]Progress {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	st := s.stateLocked(uid)
	out := make(map[string]Progress, len(st.progress))
	for k, v := range st.progress {
		out[k] = v
	}
	return out
}

func clampProgress(p Progress, chapters int) Progress {
	if chapters > 0 {
		if p.Chapter < 0 {
			p.Chapter = 0
		}
		if p.Chapter > chapters-1 {
			p.Chapter = chapters - 1
		}
	} else {
		p.Chapter = 0
	}
	if p.Scroll < 0 {
		p.Scroll = 0
	}
	if p.Scroll > 1 {
		p.Scroll = 1
	}
	if p.Percent < 0 {
		p.Percent = 0
	}
	if p.Percent > 100 {
		p.Percent = 100
	}
	return p
}

// GetProgress returns a user's stored progress for a book, clamped to bounds.
func (s *Store) GetProgress(uid, id string) Progress {
	b := s.book(id)
	chapters := 0
	if b != nil {
		chapters = len(b.parsed.Chapters)
	}
	s.userMu.Lock()
	defer s.userMu.Unlock()
	st := s.stateLocked(uid)
	return clampProgress(st.progress[id], chapters)
}

// SetProgress stores a user's progress for a book, clamping values to bounds.
func (s *Store) SetProgress(uid, id string, p Progress) (Progress, error) {
	b := s.book(id)
	if b == nil {
		return Progress{}, ErrNotFound
	}
	p = clampProgress(p, len(b.parsed.Chapters))
	s.userMu.Lock()
	defer s.userMu.Unlock()
	st := s.stateLocked(uid)
	if st.progress == nil {
		st.progress = make(map[string]Progress)
	}
	st.progress[id] = p
	if err := s.saveProgressLocked(uid, st); err != nil {
		return Progress{}, fmt.Errorf("%w: %v", ErrStorage, err)
	}
	return p, nil
}

// forgetProgress deletes one book's progress for every user, on disk and in
// memory. Errors are logged and otherwise ignored (best effort).
func (s *Store) forgetProgress(bookID string) {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	seen := make(map[string]bool)
	var uids []string
	usersDir := filepath.Join(s.dataDir, "users")
	if entries, err := os.ReadDir(usersDir); err == nil {
		for _, e := range entries {
			if e.IsDir() && !seen[e.Name()] {
				seen[e.Name()] = true
				uids = append(uids, e.Name())
			}
		}
	}
	for uid := range s.users {
		if !seen[uid] {
			seen[uid] = true
			uids = append(uids, uid)
		}
	}
	for _, uid := range uids {
		st := s.stateLocked(uid)
		if _, had := st.progress[bookID]; !had {
			continue
		}
		delete(st.progress, bookID)
		if err := s.saveProgressLocked(uid, st); err != nil {
			s.logger.Printf("警告：更新用户 %s 的进度失败: %v", uid, err)
		}
	}
}

func validTheme(v string) bool {
	switch v {
	case "paper", "celadon", "night":
		return true
	}
	return false
}

func validFont(v string) bool {
	switch v {
	case "serif", "sans", "kai":
		return true
	}
	return false
}

func validateSettings(cfg Settings) error {
	if !validTheme(cfg.Theme) {
		return fmt.Errorf("%w: theme 仅支持 paper、celadon、night", ErrBadSettings)
	}
	if !validFont(cfg.Font) {
		return fmt.Errorf("%w: font 仅支持 serif、sans、kai", ErrBadSettings)
	}
	if cfg.Size < 13 || cfg.Size > 40 {
		return fmt.Errorf("%w: size 需在 13-40 之间", ErrBadSettings)
	}
	if math.IsNaN(cfg.Line) || math.IsInf(cfg.Line, 0) || cfg.Line < 1.2 || cfg.Line > 3.0 {
		return fmt.Errorf("%w: line 需在 1.2-3.0 之间", ErrBadSettings)
	}
	return nil
}

// GetSettings returns the user's settings or the defaults.
func (s *Store) GetSettings(uid string) Settings {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	st := s.stateLocked(uid)
	if st.settings == nil {
		return DefaultSettings()
	}
	return *st.settings
}

// SetSettings validates and stores the user's settings.
func (s *Store) SetSettings(uid string, cfg Settings) (Settings, error) {
	if err := validateSettings(cfg); err != nil {
		return Settings{}, err
	}
	s.userMu.Lock()
	defer s.userMu.Unlock()
	st := s.stateLocked(uid)
	cp := cfg
	st.settings = &cp
	if err := s.saveSettingsLocked(uid, &cp); err != nil {
		return Settings{}, fmt.Errorf("%w: %v", ErrStorage, err)
	}
	return cp, nil
}

// atomicWriteFile writes data to a temporary file in the same directory, syncs
// it, then renames it over path.
func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
