package server

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/paths"
)

// Files dropped on a terminal (docs/api.md v1.17): POST /api/upload, multipart,
// every part with a filename is one file. Each file lands in
// <state>/uploads/<date>/<random>/<name> (directories 0700,
// files 0600) and the response is [{path, name, size}] in request order.
// A request is all or nothing: on any error the files it wrote are removed.
// Uploads older than uploadKeep are removed. POST /api/paste-image is an
// alias: a multipart body behaves exactly like /api/upload, a raw body is one
// pasted image (v1.10 contract, answered with {path, name, size, type}).
const (
	uploadMaxFile  = 50 << 20
	uploadMaxFiles = 20
	uploadKeep     = 7 * 24 * time.Hour
	// multipart headers and boundaries on top of the file bytes
	uploadOverhead = 1 << 20
	uploadSlotsMax = 4 // concurrent upload requests; more get 429
)

// uploadCap bounds everything under the uploads root; the oldest uploads are
// deleted to stay within it (a var so tests can use a small cap).
var uploadCap int64 = 2 << 30

// uploadSlots counts the upload requests being served. A multipart request
// can run for minutes and holds a file open, so unbounded parallelism would
// let one client fill the uploads directory and the descriptor table.
var uploadSlots = make(chan struct{}, uploadSlotsMax)

// acquireUpload takes a slot or answers 429.
func acquireUpload(w http.ResponseWriter) (release func(), ok bool) {
	select {
	case uploadSlots <- struct{}{}:
		return func() { <-uploadSlots }, true
	default:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, fmt.Errorf("同时上传的请求过多（最多 %d 个），请稍后重试", uploadSlotsMax))
		return nil, false
	}
}

var (
	pngMagic  = []byte("\x89PNG\r\n\x1a\n")
	jpegMagic = []byte("\xff\xd8\xff")
	gif7Magic = []byte("GIF87a")
	gif9Magic = []byte("GIF89a")

	// Raster image types whose bytes must match their claim (magic number).
	imageExts  = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}
	imageTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

	uploadDateDir = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	uploadRandDir = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// liveUploadDirs are the random directories requests are still writing.
// trimUploads and cleanUploads must skip them so cleanup cannot unlink a file
// another request is still copying. The registry lock also covers date-parent
// creation/removal, random-directory mkdir and marker creation, so cleanup
// cannot delete a new directory or its parent before the request registers it.
var liveUploadDirs = struct {
	sync.Mutex
	dirs map[string]bool
}{dirs: map[string]bool{}}

// uploadInProgress marks a directory whose request has not finished writing.
// A marker left by a crash older than uploadIncompleteKeep is removed by the
// sweeper; directories from older Argo versions have no marker and stay.
const (
	uploadInProgress     = ".uploading"
	uploadIncompleteKeep = time.Hour
	uploadSizeCacheTTL   = 60 * time.Second
)

type uploadSizeEntry struct {
	valid bool
	size  int64
	at    time.Time
	gen   uint64
}

var uploadSizeCache = struct {
	sync.Mutex
	byRoot map[string]*uploadSizeEntry
}{byRoot: map[string]*uploadSizeEntry{}}

func uploadSizeEntryLocked(root string) *uploadSizeEntry {
	e := uploadSizeCache.byRoot[root]
	if e == nil {
		e = &uploadSizeEntry{}
		uploadSizeCache.byRoot[root] = e
	}
	return e
}

func invalidateUploadSizeCache(root string) {
	uploadSizeCache.Lock()
	e := uploadSizeEntryLocked(root)
	e.valid = false
	e.gen++
	uploadSizeCache.Unlock()
}

// newUploadDir creates one protected upload directory and returns its release.
func newUploadDir(parent, name string) (string, func(), error) {
	path := filepath.Join(parent, name)
	liveUploadDirs.Lock()
	if err := paths.PrivateDir(parent); err != nil {
		liveUploadDirs.Unlock()
		return "", nil, err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		liveUploadDirs.Unlock()
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(path, uploadInProgress), nil, 0600); err != nil {
		os.RemoveAll(path)
		liveUploadDirs.Unlock()
		return "", nil, err
	}
	liveUploadDirs.dirs[path] = true
	liveUploadDirs.Unlock()
	var once sync.Once
	return path, func() {
		once.Do(func() {
			liveUploadDirs.Lock()
			delete(liveUploadDirs.dirs, path)
			liveUploadDirs.Unlock()
		})
	}, nil
}

// removeEmptyUploadDateDir serializes parent removal with the first claim.
func removeEmptyUploadDateDir(path string) {
	liveUploadDirs.Lock()
	os.Remove(path) // only when empty
	liveUploadDirs.Unlock()
}

// sniffImage returns the raster image type of head, or "".
func sniffImage(head []byte) string {
	switch {
	case bytes.HasPrefix(head, pngMagic):
		return "image/png"
	case bytes.HasPrefix(head, jpegMagic):
		return "image/jpeg"
	case bytes.HasPrefix(head, gif7Magic), bytes.HasPrefix(head, gif9Magic):
		return "image/gif"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// withImageExt makes the extension of name match the sniffed image type.
func withImageExt(name, kind string) string {
	want := imageTypes[kind]
	ext := strings.ToLower(filepath.Ext(name))
	if imageExts[ext] == kind {
		return name
	}
	if _, isImage := imageExts[ext]; isImage {
		name = strings.TrimSuffix(name, filepath.Ext(name))
		if name == "" {
			name = "image"
		}
	}
	return name + want
}

// uploadRoot is <state>/uploads, every level private to this user. It is
// never under $XDG_RUNTIME_DIR (BG7-01): without linger logind deletes that
// directory when the user's last session ends, and it is a small tmpfs.
func uploadRoot() (string, error) {
	root, err := paths.UploadsDir()
	if err != nil {
		return "", err
	}
	for _, d := range []string{filepath.Dir(root), root} {
		if err := paths.PrivateDir(d); err != nil {
			return "", err
		}
	}
	return root, nil
}

// uploadSink writes the files of one request and can undo all of them.
type uploadSink struct {
	root     string
	dateDir  string
	made     []string // random directories created by this request
	releases []func()
	maxFile  int64
}

type uploaded struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// uploadError is a client-facing failure with its status.
type uploadError struct {
	status int
	msg    string
}

func (e *uploadError) Error() string { return e.msg }

func newUploadSink(now time.Time) (*uploadSink, error) {
	root, err := uploadRoot()
	if err != nil {
		return nil, fmt.Errorf("远程上传目录不可用：%w", err)
	}
	cleanUploads(root, now)
	dateDir := filepath.Join(root, now.Format("2006-01-02"))
	liveUploadDirs.Lock()
	if err := paths.PrivateDir(dateDir); err != nil {
		liveUploadDirs.Unlock()
		return nil, fmt.Errorf("远程上传目录不可用：%w", err)
	}
	liveUploadDirs.Unlock()
	return &uploadSink{root: root, dateDir: dateDir, maxFile: uploadMaxFile}, nil
}

func (s *Server) newUploadSink(now time.Time) (*uploadSink, error) {
	k, err := newUploadSink(now)
	if err != nil {
		return nil, err
	}
	s.uploadSweeper.Do(func() {
		s.goBG(func() {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-ticker.C:
					if root, err := uploadRoot(); err == nil {
						cleanUploads(root, time.Now())
					}
				}
			}
		})
	})
	return k, nil
}

// put stores one file. declared is the client's Content-Type (may be empty).
func (k *uploadSink) put(rawName, declared string, body io.Reader) (uploaded, error) {
	name := paths.FileName(rawName)
	br := bufio.NewReaderSize(body, 4096)
	head, _ := br.Peek(16)
	kind := sniffImage(head)
	mediaType, _, _ := mime.ParseMediaType(declared)
	_, claimsType := imageTypes[mediaType]
	_, claimsExt := imageExts[strings.ToLower(filepath.Ext(name))]
	if (claimsType || claimsExt) && kind == "" {
		return uploaded{}, &uploadError{http.StatusBadRequest, fmt.Sprintf("「%s」不是有效的图片（文件内容与图片类型不符）", name)}
	}
	if kind != "" {
		name = withImageExt(name, kind)
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return uploaded{}, err
	}
	dir, release, err := newUploadDir(k.dateDir, hex.EncodeToString(b))
	if err != nil {
		return uploaded{}, err
	}
	k.releases = append(k.releases, release) // keep every dir protected until the request finishes
	k.made = append(k.made, dir)
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return uploaded{}, err
	}
	n, err := io.Copy(f, io.LimitReader(br, k.maxFile+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return uploaded{}, err
	}
	if n > k.maxFile {
		return uploaded{}, &uploadError{http.StatusRequestEntityTooLarge, fmt.Sprintf("「%s」超过 %d MiB", name, k.maxFile>>20)}
	}
	// Make room by deleting the oldest uploads; this request's own files stay.
	capLimit := uploadCap
	now := time.Now()
	uploadSizeCache.Lock()
	entry := uploadSizeEntryLocked(k.root)
	hit := entry.valid && now.Sub(entry.at) < uploadSizeCacheTTL && n <= capLimit && entry.size <= capLimit-n
	var genBefore uint64
	if hit {
		entry.size += n
		entry.gen++
	} else {
		entry.valid = false
		entry.gen++
		genBefore = entry.gen
	}
	uploadSizeCache.Unlock()
	if !hit {
		rem := trimUploads(k.root, capLimit, k.made)
		uploadSizeCache.Lock()
		entry := uploadSizeEntryLocked(k.root)
		if entry.gen == genBefore {
			entry.valid = true
			entry.size = rem
			entry.at = time.Now()
			entry.gen++
		} else {
			entry.valid = false
			entry.gen++
		}
		uploadSizeCache.Unlock()
		if rem > capLimit {
			return uploaded{}, &uploadError{http.StatusInsufficientStorage, fmt.Sprintf("上传目录已满（上限 %d MiB）", capLimit>>20)}
		}
	}
	if kind == "" && n == 0 && (claimsType || claimsExt) {
		return uploaded{}, &uploadError{http.StatusBadRequest, fmt.Sprintf("「%s」是空文件", name)}
	}
	// The directory is complete; a crash before this leaves the marker for
	// the sweeper instead of serving a truncated file forever.
	if err := os.Remove(filepath.Join(dir, uploadInProgress)); err != nil {
		return uploaded{}, &uploadError{http.StatusInternalServerError, "上传完成但无法标记完成，请重试"}
	}
	return uploaded{Path: path, Name: name, Size: n}, nil
}

// release unregisters every directory created by this request from liveUploadDirs.
func (k *uploadSink) release() {
	for _, fn := range k.releases {
		fn()
	}
	k.releases = nil
}

// undo removes everything this request wrote and returns what it could not remove.
func (k *uploadSink) undo() error {
	var errs []error
	for _, d := range k.made {
		if err := os.RemoveAll(d); err != nil {
			errs = append(errs, err)
		}
	}
	removeEmptyUploadDateDir(k.dateDir)
	invalidateUploadSizeCache(k.root)
	return errors.Join(errs...)
}

// failUpload answers an upload error and undoes the request.
func failUpload(w http.ResponseWriter, k *uploadSink, err error) {
	var undoErr error
	if k != nil {
		undoErr = k.undo()
	}
	withUndo := func(err error) error {
		if undoErr != nil {
			// Only the upload error determines the HTTP status and error code.
			return fmt.Errorf("%w\n部分临时上传没有删掉：%v", err, undoErr)
		}
		return err
	}
	var ue *uploadError
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &ue):
		writeError(w, ue.status, withUndo(ue))
	case errors.As(err, &tooBig):
		limit := int64(uploadMaxFile)
		if k != nil {
			limit = k.maxFile
		}
		writeError(w, http.StatusRequestEntityTooLarge, withUndo(fmt.Errorf("请求过大：一次最多 %d 个文件，每个不超过 %d MiB", uploadMaxFiles, limit>>20)))
	default:
		fail(w, withUndo(err))
	}
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	release, ok := acquireUpload(w)
	if !ok {
		return
	}
	defer release()
	s.uploadMultipart(w, r)
}

func (s *Server) uploadMultipart(w http.ResponseWriter, r *http.Request) {
	limit := int64(uploadMaxFile)
	// v1.26's native relay uses the same multipart sink with a 200 MiB cap.
	if r.URL.Query().Get("transfer") == "1" {
		limit = downloadMaxFile
	}
	r.Body = http.MaxBytesReader(w, r.Body, uploadMaxFiles*(limit+uploadOverhead))
	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, invalid("需要 multipart/form-data 请求"))
		return
	}
	k, err := s.newUploadSink(time.Now())
	if err != nil {
		fail(w, err)
		return
	}
	defer k.release()
	out := []uploaded{}
	k.maxFile = limit
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var tooBig *http.MaxBytesError
			if !errors.As(err, &tooBig) {
				err = &uploadError{http.StatusBadRequest, "multipart 格式错误"}
			}
			failUpload(w, k, err)
			return
		}
		if part.FileName() == "" { // a plain form field
			part.Close()
			continue
		}
		if len(out) == uploadMaxFiles {
			part.Close()
			failUpload(w, k, &uploadError{http.StatusRequestEntityTooLarge, fmt.Sprintf("一次最多上传 %d 个文件", uploadMaxFiles)})
			return
		}
		f, err := k.put(part.FileName(), part.Header.Get("Content-Type"), part)
		part.Close()
		if err != nil {
			failUpload(w, k, err)
			return
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		failUpload(w, k, &uploadError{http.StatusBadRequest, "没有文件"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// pasteImage is the v1.10 name of /api/upload. A raw (non-multipart) body is
// one pasted image and must be a raster image.
func (s *Server) pasteImage(w http.ResponseWriter, r *http.Request) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
		s.upload(w, r)
		return
	}
	release, ok := acquireUpload(w)
	if !ok {
		return
	}
	defer release()
	r.Body = http.MaxBytesReader(w, r.Body, uploadMaxFile)
	br := bufio.NewReaderSize(r.Body, 4096)
	head, _ := br.Peek(16)
	kind := sniffImage(head)
	if kind == "" {
		fail(w, invalid("只支持 PNG、JPEG、GIF 或 WebP 图片"))
		return
	}
	now := time.Now()
	k, err := s.newUploadSink(now)
	if err != nil {
		fail(w, err)
		return
	}
	defer k.release()
	f, err := k.put("paste-"+now.Format("20060102-150405")+imageTypes[kind], kind, br)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			err = &uploadError{http.StatusRequestEntityTooLarge, "图片超过 50 MiB"}
		}
		failUpload(w, k, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": f.Path, "name": f.Name, "size": f.Size, "type": kind})
}

// cleanUploads removes upload directories older than uploadKeep, then date
// directories left empty. Only <date>/<random> directories are touched;
// symlinks and anything else under the root stay. A missing root is not an
// error; a directory it could not read or remove is (BG67-04), and the
// sweep goes on with the others.
func cleanUploads(root string, now time.Time) error {
	days, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var (
		pinned       map[string]bool
		pinnedLoaded bool
		removedAny   bool
		errs         []error
	)
	for _, d := range days {
		if !d.IsDir() || !uploadDateDir.MatchString(d.Name()) {
			continue
		}
		dayPath := filepath.Join(root, d.Name())
		entries, err := os.ReadDir(dayPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || !uploadRandDir.MatchString(e.Name()) {
				continue
			}
			dirPath := filepath.Join(dayPath, e.Name())
			tryClean := func() (needPinned bool) {
				// Check and remove one directory under the registry lock so
				// newUploadDir cannot claim it between those operations.
				liveUploadDirs.Lock()
				defer liveUploadDirs.Unlock()
				if liveUploadDirs.dirs[dirPath] {
					return false
				}
				info, err := e.Info()
				if err != nil {
					return false // removed meanwhile
				}
				age := now.Sub(info.ModTime())
				if age <= uploadIncompleteKeep {
					return false
				}
				// An unfinished upload is removed after a short grace period; a
				// completed one follows the seven-day retention. Directories from
				// older versions have no marker and are never mistaken for partial.
				keep := uploadKeep
				if _, err := os.Stat(filepath.Join(dirPath, uploadInProgress)); err == nil {
					keep = uploadIncompleteKeep
				}
				if age <= keep {
					return false
				}
				if keep == uploadKeep {
					if !pinnedLoaded {
						return true
					}
					if pinned[dirPath] {
						return false // a completed upload a waiting message still names
					}
				}
				removedAny = true
				if err := os.RemoveAll(dirPath); err != nil {
					errs = append(errs, err)
					// What RemoveAll took out of the directory bumped its mtime;
					// put it back so the next sweep still sees it as expired.
					os.Chtimes(dirPath, info.ModTime(), info.ModTime())
				}
				return false
			}
			if tryClean() {
				var qerr error
				pinned, qerr = queuedUploadDirs(root) // BG104-03: still named by a waiting message
				pinnedLoaded = true
				if qerr != nil {
					log.Printf("uploads: not cleaned, a queue file is unreadable: %v", qerr) // BG129-02
					if removedAny {
						invalidateUploadSizeCache(root)
					}
					return fmt.Errorf("uploads not cleaned, a queue file is unreadable: %w", qerr)
				}
				tryClean()
			}
		}
		removeEmptyUploadDateDir(dayPath)
	}
	if removedAny {
		invalidateUploadSizeCache(root)
	}
	return errors.Join(errs...)
}

// trimUploads deletes the oldest <date>/<random> upload directories (never
// those in protect) until everything under root fits in limit, and returns
// the size that remains. When protect alone exceeds limit nothing is deleted. Sizes count regular files only; symlinks are not
// followed.
func trimUploads(root string, limit int64, protect []string) int64 {
	type dir struct {
		path string
		mod  time.Time
		size int64
	}
	// Snapshot live directories briefly under lock so concurrent uploads are not
	// blocked behind queue JSON parsing and full-directory walks; re-check each
	// deletion candidate under liveUploadDirs.Lock before removing it.
	keep := make(map[string]bool, len(protect))
	for _, p := range protect {
		keep[p] = true
	}
	liveUploadDirs.Lock()
	for p := range liveUploadDirs.dirs {
		keep[p] = true
	}
	liveUploadDirs.Unlock()
	var total, own int64
	var old []dir
	days, _ := os.ReadDir(root)
	for _, d := range days {
		if !d.IsDir() || !uploadDateDir.MatchString(d.Name()) {
			continue
		}
		dayPath := filepath.Join(root, d.Name())
		entries, _ := os.ReadDir(dayPath)
		for _, e := range entries {
			if !e.IsDir() || !uploadRandDir.MatchString(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			path := filepath.Join(dayPath, e.Name())
			var size int64
			filepath.WalkDir(path, func(_ string, de os.DirEntry, err error) error {
				if err == nil && de.Type().IsRegular() {
					if fi, err := de.Info(); err == nil {
						size += fi.Size()
					}
				}
				return nil
			})
			total += size
			if keep[path] {
				own += size
			} else {
				old = append(old, dir{path, info.ModTime(), size})
			}
		}
	}
	if total <= limit || own > limit {
		return total
	}
	pinned, err := queuedUploadDirs(root) // BG104-03
	if err != nil {
		log.Printf("uploads: not trimmed, a queue file is unreadable: %v", err) // BG129-02
		return total
	}
	if len(pinned) > 0 {
		for _, d := range old {
			if pinned[d.path] {
				own += d.size
			}
		}
		if own > limit {
			return total
		}
	}
	sort.Slice(old, func(i, j int) bool { return old[i].mod.Before(old[j].mod) })
	for _, d := range old {
		if total <= limit {
			break
		}
		if pinned[d.path] {
			continue
		}
		removed := false
		liveUploadDirs.Lock()
		if !liveUploadDirs.dirs[d.path] {
			if os.RemoveAll(d.path) == nil {
				removed = true
			}
		}
		liveUploadDirs.Unlock()
		if removed {
			total -= d.size
		}
	}
	return total
}
