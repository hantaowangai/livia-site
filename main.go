// Livia — a self-hosted family photo & video server.
//
// Design goals:
//   - Store as much as the disk holds: uploads stream straight to disk, never buffered in RAM.
//   - Zero third-party requests from the browser, so the site works from mainland China
//     (no Google Fonts, CDNs, analytics or embeds). Only the Go standard library is used.
//   - Small server-made thumbnails so the gallery is usable on slow cross-border links.
//   - Automatic categories: photo/video, capture month, and the child's age at capture.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

// ---------- model ----------

type Item struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind"` // "photo" | "video"
	MIME       string    `json:"mime"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	Category   string    `json:"category"`
	TakenAt    time.Time `json:"takenAt"`
	TakenFrom  string    `json:"takenFrom"` // "exif" | "file" | "upload"
	UploadedAt time.Time `json:"uploadedAt"`
	Path       string    `json:"path,omitempty"` // relative to <data>/media; hidden from API
	HasThumb   bool      `json:"hasThumb"`
}

type ItemView struct {
	Item
	AgeMonths int    `json:"ageMonths"`
	AgeLabel  string `json:"ageLabel"`
	Month     string `json:"month"`
	URL       string `json:"url"`
	ThumbURL  string `json:"thumbUrl,omitempty"`
}

// ---------- store: append-only JSONL index, in-memory map ----------

type Store struct {
	mu     sync.RWMutex
	file   string
	items  map[string]*Item
	byHash map[string]string
}

func openStore(path string) (*Store, error) {
	s := &Store{file: path, items: map[string]*Item{}, byHash: map[string]string{}}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var it Item
		if json.Unmarshal(sc.Bytes(), &it) == nil && it.ID != "" {
			s.items[it.ID] = &it
			s.byHash[it.SHA256] = it.ID
		}
	}
	return s, sc.Err()
}

func (s *Store) add(it *Item) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(s.file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(it)
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	s.items[it.ID] = it
	s.byHash[it.SHA256] = it.ID
	return nil
}

// rewriteLocked compacts the index atomically (write temp, fsync, rename).
func (s *Store) rewriteLocked() error {
	tmp := s.file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, it := range s.items {
		b, _ := json.Marshal(it)
		w.Write(append(b, '\n'))
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()
	return os.Rename(tmp, s.file)
}

func (s *Store) get(id string) (*Item, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	it, ok := s.items[id]
	return it, ok
}

func (s *Store) findHash(h string) (*Item, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.byHash[h]
	if !ok {
		return nil, false
	}
	return s.items[id], true
}

func (s *Store) remove(id string) (*Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	delete(s.items, id)
	delete(s.byHash, it.SHA256)
	return it, s.rewriteLocked()
}

func (s *Store) setCategory(id, cat string) (*Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	it.Category = cat
	return it, s.rewriteLocked()
}

func (s *Store) all() []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		out = append(out, *it)
	}
	return out
}

// ---------- app ----------

type App struct {
	dataDir   string
	mediaDir  string
	thumbDir  string
	tmpDir    string
	store     *Store
	maxUpload int64
	birth     time.Time
	childName string
	user      string
	pass      string
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func main() {
	a := &App{
		dataDir:   env("DATA_DIR", "./data"),
		childName: env("CHILD_NAME", "Livia"),
		user:      os.Getenv("AUTH_USER"),
		pass:      os.Getenv("AUTH_PASS"),
	}
	gb, _ := strconv.ParseFloat(env("MAX_UPLOAD_GB", "20"), 64)
	a.maxUpload = int64(gb * (1 << 30))
	if b := os.Getenv("BIRTHDATE"); b != "" {
		t, err := time.Parse("2006-01-02", b)
		if err != nil {
			log.Fatalf("BIRTHDATE must be YYYY-MM-DD: %v", err)
		}
		a.birth = t
	}
	a.mediaDir = filepath.Join(a.dataDir, "media")
	a.thumbDir = filepath.Join(a.dataDir, "thumbs")
	a.tmpDir = filepath.Join(a.dataDir, "tmp")
	for _, d := range []string{a.mediaDir, a.thumbDir, a.tmpDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			log.Fatal(err)
		}
	}
	// Leftovers from interrupted uploads.
	if ents, err := os.ReadDir(a.tmpDir); err == nil {
		for _, e := range ents {
			os.Remove(filepath.Join(a.tmpDir, e.Name()))
		}
	}
	st, err := openStore(filepath.Join(a.dataDir, "index.jsonl"))
	if err != nil {
		log.Fatal(err)
	}
	a.store = st
	if a.user == "" || a.pass == "" {
		log.Println("WARNING: AUTH_USER/AUTH_PASS not set — site is open to anyone who can reach it")
	}

	sub, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(sub))
	mux.HandleFunc("GET /api/items", a.handleList)
	mux.HandleFunc("GET /api/stats", a.handleStats)
	mux.HandleFunc("POST /api/upload", a.handleUpload)
	mux.HandleFunc("PATCH /api/items/{id}", a.handlePatch)
	mux.HandleFunc("DELETE /api/items/{id}", a.handleDelete)
	mux.HandleFunc("GET /media/{id}", a.handleMedia)
	mux.HandleFunc("GET /thumb/{id}", a.handleThumb)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	addr := env("ADDR", ":8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           logReq(a.auth(securityHeaders(mux))),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No Read/WriteTimeout: multi-GB uploads and video streams on slow links can take hours.
	}
	log.Printf("serving %s's gallery on %s, data in %s (max upload %.1f GB)", a.childName, addr, a.dataDir, gb)
	log.Fatal(srv.ListenAndServe())
}

// ---------- middleware ----------

func (a *App) auth(next http.Handler) http.Handler {
	if a.user == "" || a.pass == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(u), []byte(a.user)) != 1 ||
			subtle.ConstantTimeCompare([]byte(p), []byte(a.pass)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Family gallery", charset="UTF-8"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// 'self' only: guarantees the page never reaches a third-party host
		// (important for mainland China, where Google-hosted assets are blocked).
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

func logReq(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, sw.code, time.Since(start).Round(time.Millisecond))
	})
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	jsonOut(w, code, map[string]string{"error": msg})
}

// ---------- categories ----------

func ageMonths(birth, t time.Time) int {
	m := (t.Year()-birth.Year())*12 + int(t.Month()) - int(birth.Month())
	if t.Day() < birth.Day() {
		m--
	}
	return m
}

func ageLabel(m int) string {
	switch {
	case m < 0:
		return "Before birth"
	case m == 0:
		return "Newborn"
	case m < 12:
		return fmt.Sprintf("%d months", m)
	case m%12 == 0:
		return fmt.Sprintf("%d years", m/12)
	default:
		return fmt.Sprintf("%dy %dm", m/12, m%12)
	}
}

func (a *App) view(it Item) ItemView {
	v := ItemView{Item: it, Month: it.TakenAt.Format("2006-01"), URL: "/media/" + it.ID, AgeMonths: -9999}
	v.Path = ""
	if it.HasThumb {
		v.ThumbURL = "/thumb/" + it.ID
	}
	if !a.birth.IsZero() {
		v.AgeMonths = ageMonths(a.birth, it.TakenAt)
		v.AgeLabel = ageLabel(v.AgeMonths)
	}
	return v
}

func cleanCategory(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40])
	}
	if s == "" {
		s = "General"
	}
	return s
}

// ---------- handlers ----------

func (a *App) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind, cat := q.Get("kind"), q.Get("category")
	out := []ItemView{}
	for _, it := range a.store.all() {
		if kind != "" && it.Kind != kind {
			continue
		}
		if cat != "" && it.Category != cat {
			continue
		}
		out = append(out, a.view(it))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TakenAt.After(out[j].TakenAt) })
	jsonOut(w, 200, out)
}

func (a *App) handleStats(w http.ResponseWriter, r *http.Request) {
	var fsst syscall.Statfs_t
	var total, free uint64
	if err := syscall.Statfs(a.dataDir, &fsst); err == nil {
		total = fsst.Blocks * uint64(fsst.Bsize)
		free = fsst.Bavail * uint64(fsst.Bsize)
	}
	cats := map[string]int{}
	kinds := map[string]int{}
	var used int64
	for _, it := range a.store.all() {
		cats[it.Category]++
		kinds[it.Kind]++
		used += it.Size
	}
	jsonOut(w, 200, map[string]any{
		"childName":   a.childName,
		"birthdate":   dateOrEmpty(a.birth),
		"diskTotal":   total,
		"diskFree":    free,
		"libraryUsed": used,
		"categories":  cats,
		"kinds":       kinds,
		"maxUpload":   a.maxUpload,
	})
}

func dateOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02")
}

// handleUpload accepts one file per request as multipart/form-data.
// Text fields (category, takenAt in epoch ms) must precede the file part.
func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, a.maxUpload)
	mr, err := r.MultipartReader()
	if err != nil {
		jsonErr(w, 400, "expected multipart/form-data")
		return
	}
	fields := map[string]string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			jsonErr(w, uploadErrCode(err), err.Error())
			return
		}
		if part.FileName() == "" {
			b, _ := io.ReadAll(io.LimitReader(part, 1024))
			fields[part.FormName()] = string(b)
			continue
		}
		it, dup, err := a.saveFile(part, fields)
		if err != nil {
			jsonErr(w, uploadErrCode(err), err.Error())
			return
		}
		code := http.StatusCreated
		if dup {
			code = http.StatusOK
		}
		jsonOut(w, code, map[string]any{"item": a.view(*it), "duplicate": dup})
		return
	}
	jsonErr(w, 400, "no file in request")
}

var errUnsupported = errors.New("only photos and videos are supported")

func uploadErrCode(err error) int {
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errUnsupported):
		return http.StatusUnsupportedMediaType
	case errors.Is(err, syscall.ENOSPC):
		return http.StatusInsufficientStorage
	}
	return http.StatusBadRequest
}

var extMIME = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
	".webp": "image/webp", ".heic": "image/heic", ".heif": "image/heif", ".avif": "image/avif",
	".mp4": "video/mp4", ".m4v": "video/x-m4v", ".mov": "video/quicktime", ".webm": "video/webm",
	".mkv": "video/x-matroska", ".3gp": "video/3gpp",
}

func detectMIME(head []byte, name string) string {
	sniff := http.DetectContentType(head)
	if strings.HasPrefix(sniff, "image/") || strings.HasPrefix(sniff, "video/") {
		return sniff
	}
	return extMIME[strings.ToLower(filepath.Ext(name))]
}

func kindOf(m string) string {
	switch {
	case strings.HasPrefix(m, "image/"):
		return "photo"
	case strings.HasPrefix(m, "video/"):
		return "video"
	}
	return ""
}

func newID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *App) saveFile(part *multipart.Part, fields map[string]string) (*Item, bool, error) {
	name := filepath.Base(part.FileName())
	tmp, err := os.CreateTemp(a.tmpDir, "up-*")
	if err != nil {
		return nil, false, err
	}
	keep := false
	defer func() {
		if !keep {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	head := make([]byte, 512)
	n, err := io.ReadFull(part, head)
	if err != nil && err != io.ErrUnexpectedEOF {
		if err == io.EOF {
			return nil, false, errors.New("empty file")
		}
		return nil, false, err
	}
	head = head[:n]
	mt := detectMIME(head, name)
	kind := kindOf(mt)
	if kind == "" {
		return nil, false, errUnsupported
	}

	h := sha256.New()
	mw := io.MultiWriter(tmp, h)
	if _, err := mw.Write(head); err != nil {
		return nil, false, err
	}
	copied, err := io.Copy(mw, part) // streams to disk; memory stays flat regardless of size
	if err != nil {
		return nil, false, err
	}
	if err := tmp.Sync(); err != nil {
		return nil, false, err
	}
	tmp.Close()
	sum := hex.EncodeToString(h.Sum(nil))

	if existing, ok := a.store.findHash(sum); ok {
		return existing, true, nil // deferred cleanup removes the temp file
	}

	// Capture time: EXIF DateTimeOriginal > file lastModified from the browser > now.
	takenAt, from := time.Now(), "upload"
	if ms, err := strconv.ParseInt(fields["takenAt"], 10, 64); err == nil && ms > 0 {
		takenAt, from = time.UnixMilli(ms), "file"
	}
	var orient int
	if mt == "image/jpeg" {
		if ex, err := readExif(tmp.Name()); err == nil {
			orient = ex.Orientation
			if !ex.Taken.IsZero() {
				takenAt, from = ex.Taken, "exif"
			}
		}
	}

	id := newID()
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
			ext = exts[0]
		}
	}
	rel := filepath.Join(takenAt.Format("2006"), takenAt.Format("01"), id+ext)
	dst := filepath.Join(a.mediaDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return nil, false, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return nil, false, err
	}
	keep = true

	it := &Item{
		ID: id, Name: name, Kind: kind, MIME: mt, Size: copied + int64(n), SHA256: sum,
		Category: cleanCategory(fields["category"]), TakenAt: takenAt, TakenFrom: from,
		UploadedAt: time.Now(), Path: rel,
	}
	if kind == "photo" {
		if err := makeThumb(dst, filepath.Join(a.thumbDir, id+".jpg"), orient); err == nil {
			it.HasThumb = true
		} else {
			log.Printf("thumb %s (%s): %v", id, mt, err)
		}
	}
	if err := a.store.add(it); err != nil {
		os.Remove(dst)
		return nil, false, err
	}
	return it, false, nil
}

func (a *App) handleMedia(w http.ResponseWriter, r *http.Request) {
	it, ok := a.store.get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(a.mediaDir, it.Path))
	if err != nil {
		http.Error(w, "file missing", 500)
		return
	}
	defer f.Close()
	disp := "inline"
	if r.URL.Query().Get("download") == "1" {
		disp = "attachment"
	}
	w.Header().Set("Content-Type", it.MIME)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": it.Name}))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	// ServeContent handles Range requests, so videos seek without downloading everything.
	http.ServeContent(w, r, it.Name, it.UploadedAt, f)
}

func (a *App) handleThumb(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	it, ok := a.store.get(id)
	if !ok || !it.HasThumb {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(a.thumbDir, id+".jpg"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, id+".jpg", it.UploadedAt, f)
}

func (a *App) handlePatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Category string `json:"category"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		jsonErr(w, 400, "invalid JSON")
		return
	}
	it, err := a.store.setCategory(r.PathValue("id"), cleanCategory(body.Category))
	if errors.Is(err, os.ErrNotExist) {
		jsonErr(w, 404, "not found")
		return
	}
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	jsonOut(w, 200, a.view(*it))
}

func (a *App) handleDelete(w http.ResponseWriter, r *http.Request) {
	it, err := a.store.remove(r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		jsonErr(w, 404, "not found")
		return
	}
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	os.Remove(filepath.Join(a.mediaDir, it.Path))
	os.Remove(filepath.Join(a.thumbDir, it.ID+".jpg"))
	w.WriteHeader(http.StatusNoContent)
}

// ---------- thumbnails (stdlib only: JPEG, PNG, GIF) ----------

const thumbMax = 480

func makeThumb(src, dst string, orient int) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return err
	}
	if cfg.Width*cfg.Height > 120_000_000 { // guard against decompression bombs
		return errors.New("image too large to thumbnail")
	}
	f.Seek(0, io.SeekStart)
	img, _, err := image.Decode(f)
	if err != nil {
		return err
	}
	t := orientImage(downscale(img, thumbMax), orient)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, t, &jpeg.Options{Quality: 78}); err != nil {
		return err
	}
	return os.WriteFile(dst, buf.Bytes(), 0o640)
}

// downscale is a box filter: averages source pixels into each target pixel.
func downscale(src image.Image, max int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	scale := float64(max) / float64(sw)
	if sh > sw {
		scale = float64(max) / float64(sh)
	}
	if scale > 1 {
		scale = 1
	}
	dw, dh := int(float64(sw)*scale+0.5), int(float64(sh)*scale+0.5)
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := y*sh/dh, (y+1)*sh/dh
		if y1 == y0 {
			y1 = y0 + 1
		}
		for x := 0; x < dw; x++ {
			x0, x1 := x*sw/dw, (x+1)*sw/dw
			if x1 == x0 {
				x1 = x0 + 1
			}
			var r, g, bl, n uint64
			// Sample at most a 4x4 grid per box to keep large photos fast.
			stepY, stepX := max1((y1-y0)/4), max1((x1-x0)/4)
			for sy := y0; sy < y1; sy += stepY {
				for sx := x0; sx < x1; sx += stepX {
					cr, cg, cb, _ := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r, g, bl, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), n+1
				}
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(r/n>>8), uint8(g/n>>8), uint8(bl/n>>8), 255
		}
	}
	return dst
}

func max1(v int) int {
	if v < 1 {
		return 1
	}
	return v
}

// orientImage applies EXIF orientation so phone photos aren't sideways.
func orientImage(src *image.RGBA, o int) image.Image {
	if o <= 1 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	swap := o >= 5
	dw, dh := w, h
	if swap {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var nx, ny int
			switch o {
			case 2:
				nx, ny = w-1-x, y
			case 3:
				nx, ny = w-1-x, h-1-y
			case 4:
				nx, ny = x, h-1-y
			case 5:
				nx, ny = y, x
			case 6:
				nx, ny = h-1-y, x
			case 7:
				nx, ny = h-1-y, w-1-x
			case 8:
				nx, ny = y, w-1-x
			}
			dst.Set(nx, ny, src.At(x, y))
		}
	}
	return dst
}

// ---------- minimal EXIF reader (orientation + DateTimeOriginal) ----------

type exifInfo struct {
	Orientation int
	Taken       time.Time
}

func readExif(path string) (exifInfo, error) {
	var info exifInfo
	f, err := os.Open(path)
	if err != nil {
		return info, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	soi := make([]byte, 2)
	if _, err := io.ReadFull(r, soi); err != nil || soi[0] != 0xFF || soi[1] != 0xD8 {
		return info, errors.New("not a JPEG")
	}
	for i := 0; i < 32; i++ { // scan the first segments for APP1/Exif
		hdr := make([]byte, 4)
		if _, err := io.ReadFull(r, hdr); err != nil || hdr[0] != 0xFF {
			return info, errors.New("no exif")
		}
		size := int(binary.BigEndian.Uint16(hdr[2:])) - 2
		if size < 0 || size > 1<<20 {
			return info, errors.New("bad segment")
		}
		seg := make([]byte, size)
		if _, err := io.ReadFull(r, seg); err != nil {
			return info, err
		}
		if hdr[1] == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return parseTIFF(seg[6:])
		}
		if hdr[1] == 0xDA { // start of scan — no more metadata
			break
		}
	}
	return info, errors.New("no exif")
}

func parseTIFF(t []byte) (exifInfo, error) {
	var info exifInfo
	if len(t) < 8 {
		return info, errors.New("short tiff")
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return info, errors.New("bad byte order")
	}
	readIFD := func(off uint32, fn func(tag, typ uint16, cnt, val uint32)) {
		if int(off)+2 > len(t) {
			return
		}
		n := int(bo.Uint16(t[off:]))
		for i := 0; i < n; i++ {
			e := int(off) + 2 + i*12
			if e+12 > len(t) {
				return
			}
			fn(bo.Uint16(t[e:]), bo.Uint16(t[e+2:]), bo.Uint32(t[e+4:]), bo.Uint32(t[e+8:]))
		}
	}
	var exifOff uint32
	readIFD(bo.Uint32(t[4:]), func(tag, typ uint16, cnt, val uint32) {
		switch tag {
		case 0x0112: // Orientation (SHORT, value in the first 2 bytes of the field)
			if bo == binary.BigEndian {
				info.Orientation = int(val >> 16)
			} else {
				info.Orientation = int(val & 0xFFFF)
			}
		case 0x8769:
			exifOff = val
		}
	})
	if exifOff != 0 {
		readIFD(exifOff, func(tag, typ uint16, cnt, val uint32) {
			if tag == 0x9003 && cnt >= 19 && int(val)+19 <= len(t) { // DateTimeOriginal "YYYY:MM:DD HH:MM:SS"
				if ts, err := time.ParseInLocation("2006:01:02 15:04:05", string(t[val:val+19]), time.Local); err == nil {
					info.Taken = ts
				}
			}
		})
	}
	return info, nil
}
