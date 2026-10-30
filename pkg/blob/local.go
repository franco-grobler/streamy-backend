package blob

import (
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // ETags are content fingerprints, as S3's are, not a security boundary.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"
)

// Local stores objects under a directory.
//
// It exists so tests need no container and the platform can run without an
// S3 store. Multipart parts are staged as separate files and concatenated on
// completion, and pre-signed URLs are HMAC-signed and served by Handler. It
// is not built to be fast, and the load experiments do not use it.
type Local struct {
	root    *os.Root
	baseURL string
	secret  []byte
}

const (
	metaDir    = ".meta"
	uploadsDir = ".uploads"
)

// NewLocal stores objects under dir, which is created if missing. baseURL is
// where Handler is reachable, e.g. http://localhost:8080/blob, and secret
// signs the URLs it issues.
func NewLocal(dir, baseURL string, secret []byte) (*Local, error) {
	if len(secret) == 0 {
		return nil, errors.New("blob: local store needs a signing secret")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create %s: %w", dir, err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("blob: open %s: %w", dir, err)
	}

	return &Local{root: root, baseURL: strings.TrimRight(baseURL, "/"), secret: secret}, nil
}

// validKey rejects keys that are not plain relative paths. Keys come from
// Keys, never from users, but the store does not rely on that.
func validKey(key string) error {
	if key == "" || strings.HasPrefix(key, "/") || strings.HasPrefix(key, ".") ||
		path.Clean(key) != key || !fs.ValidPath(key) {
		return fmt.Errorf("blob: invalid key %q", key)
	}

	return nil
}

type localMeta struct {
	ContentType string            `json:"contentType"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	ETag        string            `json:"etag"`
}

func (l *Local) writeFile(name string, r io.Reader) (int64, string, error) {
	if err := l.root.MkdirAll(path.Dir(name), 0o750); err != nil {
		return 0, "", fmt.Errorf("blob: mkdir: %w", err)
	}

	// Write to a temporary name and rename, so a reader never sees half an
	// object.
	tmp := name + ".tmp-" + uuid.NewV4().String()
	f, err := l.root.Create(tmp)
	if err != nil {
		return 0, "", fmt.Errorf("blob: create: %w", err)
	}

	hash := md5.New() //nolint:gosec // See the import.
	n, err := io.Copy(io.MultiWriter(f, hash), r)
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		_ = l.root.Remove(tmp)
		return 0, "", fmt.Errorf("blob: write: %w", err)
	}

	if err := l.root.Rename(tmp, name); err != nil {
		_ = l.root.Remove(tmp)
		return 0, "", fmt.Errorf("blob: rename: %w", err)
	}

	return n, hex.EncodeToString(hash.Sum(nil)), nil
}

func (l *Local) writeMeta(key string, meta localMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}

	_, _, err = l.writeFile(path.Join(metaDir, key+".json"), strings.NewReader(string(data)))

	return err
}

func (l *Local) readMeta(key string) localMeta {
	var meta localMeta

	data, err := l.root.ReadFile(path.Join(metaDir, key+".json"))
	if err == nil {
		_ = json.Unmarshal(data, &meta)
	}
	if meta.ContentType == "" {
		meta.ContentType = mime.TypeByExtension(path.Ext(key))
	}
	if meta.ContentType == "" {
		meta.ContentType = "application/octet-stream"
	}

	return meta
}

// Put writes an object.
func (l *Local) Put(_ context.Context, key string, r io.Reader, opts PutOptions) (Object, error) {
	if err := validKey(key); err != nil {
		return Object{}, err
	}

	_, etag, err := l.writeFile(key, r)
	if err != nil {
		return Object{}, err
	}

	if err := l.writeMeta(
		key,
		localMeta{ContentType: opts.ContentType, Metadata: opts.Metadata, ETag: etag},
	); err != nil {
		return Object{}, err
	}

	return l.Stat(context.Background(), key)
}

// Get opens an object for reading.
func (l *Local) Get(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	obj, err := l.Stat(ctx, key)
	if err != nil {
		return nil, Object{}, err
	}

	f, err := l.root.Open(key)
	if err != nil {
		return nil, Object{}, notFound(err)
	}

	return f, obj, nil
}

// GetRange reads length bytes from offset. A negative length reads to the
// end.
func (l *Local) GetRange(
	_ context.Context,
	key string,
	offset, length int64,
) (io.ReadCloser, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}

	f, err := l.root.Open(key)
	if err != nil {
		return nil, notFound(err)
	}

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("blob: seek: %w", err)
	}

	if length < 0 {
		return f, nil
	}

	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

// Stat describes an object.
func (l *Local) Stat(_ context.Context, key string) (Object, error) {
	if err := validKey(key); err != nil {
		return Object{}, err
	}

	info, err := l.root.Stat(key)
	if err != nil {
		return Object{}, notFound(err)
	}
	if info.IsDir() {
		return Object{}, ErrNotFound
	}

	meta := l.readMeta(key)

	return Object{
		Key:          key,
		Size:         info.Size(),
		ContentType:  meta.ContentType,
		ETag:         meta.ETag,
		LastModified: info.ModTime().UTC(),
		Metadata:     meta.Metadata,
	}, nil
}

// Delete removes an object. Deleting a missing object is not an error, as
// with S3.
func (l *Local) Delete(_ context.Context, key string) error {
	if err := validKey(key); err != nil {
		return err
	}

	if err := l.root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("blob: delete: %w", err)
	}
	_ = l.root.Remove(path.Join(metaDir, key+".json"))

	return nil
}

// List yields every object whose key starts with prefix, in key order.
func (l *Local) List(_ context.Context, prefix string) iter.Seq2[Object, error] {
	return func(yield func(Object, error) bool) {
		var keys []string

		err := fs.WalkDir(l.root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if p == metaDir || p == uploadsDir {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(p, prefix) && !strings.Contains(path.Base(p), ".tmp-") {
				keys = append(keys, p)
			}
			return nil
		})
		if err != nil {
			yield(Object{}, fmt.Errorf("blob: list: %w", err))
			return
		}

		slices.Sort(keys)
		for _, key := range keys {
			obj, err := l.Stat(context.Background(), key)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if !yield(obj, err) {
				return
			}
		}
	}
}

func uploadDir(key string, id UploadID) string {
	sum := sha256.Sum256([]byte(key))
	return path.Join(uploadsDir, hex.EncodeToString(sum[:8])+"-"+string(id))
}

// CreateMultipart begins a multipart upload.
func (l *Local) CreateMultipart(_ context.Context, key string, opts PutOptions) (UploadID, error) {
	if err := validKey(key); err != nil {
		return "", err
	}

	id := UploadID(uuid.NewV4().String())
	dir := uploadDir(key, id)
	if err := l.root.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("blob: create upload: %w", err)
	}

	data, _ := json.Marshal(localMeta{ContentType: opts.ContentType, Metadata: opts.Metadata})
	if _, _, err := l.writeFile(
		path.Join(dir, "meta.json"),
		strings.NewReader(string(data)),
	); err != nil {
		return "", err
	}

	return id, nil
}

func (l *Local) uploadExists(key string, id UploadID) error {
	if _, err := l.root.Stat(path.Join(uploadDir(key, id), "meta.json")); err != nil {
		return fmt.Errorf("blob: upload %s: %w", id, ErrNotFound)
	}

	return nil
}

func partName(n int) string { return fmt.Sprintf("part-%05d", n) }

// PutPart writes one part.
func (l *Local) PutPart(
	_ context.Context,
	key string,
	id UploadID,
	part int,
	r io.Reader,
) (Part, error) {
	if err := validKey(key); err != nil {
		return Part{}, err
	}
	if part < 1 || part > 10000 {
		return Part{}, fmt.Errorf("blob: part number %d out of range", part)
	}
	if err := l.uploadExists(key, id); err != nil {
		return Part{}, err
	}

	n, etag, err := l.writeFile(path.Join(uploadDir(key, id), partName(part)), r)
	if err != nil {
		return Part{}, err
	}

	return Part{Number: part, ETag: etag, Size: n}, nil
}

// ListParts reports the parts written so far.
func (l *Local) ListParts(_ context.Context, key string, id UploadID) ([]Part, error) {
	if err := l.uploadExists(key, id); err != nil {
		return nil, err
	}

	entries, err := l.root.FS().(fs.ReadDirFS).ReadDir(uploadDir(key, id))
	if err != nil {
		return nil, fmt.Errorf("blob: list parts: %w", err)
	}

	var parts []Part
	for _, e := range entries {
		n, ok := strings.CutPrefix(e.Name(), "part-")
		if !ok || strings.Contains(n, ".tmp-") {
			continue
		}
		number, err := strconv.Atoi(n)
		if err != nil {
			continue
		}

		name := path.Join(uploadDir(key, id), e.Name())
		data, err := l.root.Open(name)
		if err != nil {
			return nil, err
		}
		hash := md5.New() //nolint:gosec // See the import.
		size, err := io.Copy(hash, data)
		_ = data.Close()
		if err != nil {
			return nil, err
		}

		parts = append(
			parts,
			Part{Number: number, ETag: hex.EncodeToString(hash.Sum(nil)), Size: size},
		)
	}

	return parts, nil
}

// CompleteMultipart concatenates the named parts, in order, into the object.
func (l *Local) CompleteMultipart(
	ctx context.Context,
	key string,
	id UploadID,
	parts []Part,
) (Object, error) {
	if err := l.uploadExists(key, id); err != nil {
		return Object{}, err
	}
	if len(parts) == 0 {
		return Object{}, errors.New("blob: complete needs at least one part")
	}

	landed, err := l.ListParts(ctx, key, id)
	if err != nil {
		return Object{}, err
	}
	etags := map[int]string{}
	for _, p := range landed {
		etags[p.Number] = p.ETag
	}

	ordered := slices.Clone(parts)
	slices.SortFunc(ordered, func(a, b Part) int { return a.Number - b.Number })

	dir := uploadDir(key, id)
	readers := make([]io.Reader, 0, len(ordered))
	var closers []io.Closer
	defer func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}()

	for i, p := range ordered {
		if i > 0 && ordered[i-1].Number == p.Number {
			return Object{}, fmt.Errorf("blob: part %d listed twice", p.Number)
		}
		etag, ok := etags[p.Number]
		if !ok {
			return Object{}, fmt.Errorf("blob: part %d has not been uploaded", p.Number)
		}
		if strings.Trim(p.ETag, `"`) != etag {
			return Object{}, fmt.Errorf("blob: part %d ETag does not match", p.Number)
		}

		f, err := l.root.Open(path.Join(dir, partName(p.Number)))
		if err != nil {
			return Object{}, err
		}
		closers = append(closers, f)
		readers = append(readers, f)
	}

	var meta localMeta
	if data, err := l.root.ReadFile(path.Join(dir, "meta.json")); err == nil {
		_ = json.Unmarshal(data, &meta)
	}

	obj, err := l.Put(ctx, key, io.MultiReader(readers...), PutOptions{
		ContentType: meta.ContentType,
		Metadata:    meta.Metadata,
	})
	if err != nil {
		return Object{}, err
	}

	_ = l.root.RemoveAll(dir)

	return obj, nil
}

// AbortMultipart discards an upload's parts.
func (l *Local) AbortMultipart(_ context.Context, key string, id UploadID) error {
	if err := validKey(key); err != nil {
		return err
	}

	if err := l.root.RemoveAll(uploadDir(key, id)); err != nil {
		return fmt.Errorf("blob: abort: %w", err)
	}

	return nil
}

// Presign issues a URL for Handler.
func (l *Local) Presign(
	_ context.Context,
	key string,
	op Operation,
	ttl time.Duration,
) (string, error) {
	if err := validKey(key); err != nil {
		return "", err
	}

	return l.sign(key, op, "", 0, "", ttl), nil
}

// PresignPut issues a PUT URL that also signs the Content-Type the client
// must send, as S3 does with a signed header. Handler refuses a request
// with any other type.
func (l *Local) PresignPut(
	_ context.Context,
	key, contentType string,
	ttl time.Duration,
) (string, error) {
	if err := validKey(key); err != nil {
		return "", err
	}

	return l.sign(key, OpPut, "", 0, contentType, ttl), nil
}

// PresignPart issues a URL the client PUTs one part to.
func (l *Local) PresignPart(
	_ context.Context,
	key string,
	id UploadID,
	part int,
	ttl time.Duration,
) (string, error) {
	if err := validKey(key); err != nil {
		return "", err
	}

	return l.sign(key, OpPut, id, part, "", ttl), nil
}

// PublicURL is the unsigned URL of an object.
func (l *Local) PublicURL(key string) string {
	return l.baseURL + "/" + key
}

func (l *Local) signature(
	key string,
	op Operation,
	id UploadID,
	part int,
	contentType string,
	expires int64,
) string {
	mac := hmac.New(sha256.New, l.secret)
	_, _ = fmt.Fprintf(mac, "%s\n%s\n%s\n%d\n%d", op, key, id, part, expires)
	if contentType != "" {
		_, _ = fmt.Fprintf(mac, "\n%s", contentType)
	}

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (l *Local) sign(
	key string,
	op Operation,
	id UploadID,
	part int,
	contentType string,
	ttl time.Duration,
) string {
	expires := time.Now().Add(ttl).Unix()

	q := url.Values{}
	q.Set("op", string(op))
	q.Set("expires", strconv.FormatInt(expires, 10))
	if id != "" {
		q.Set("uploadId", string(id))
		q.Set("partNumber", strconv.Itoa(part))
	}
	if contentType != "" {
		q.Set("contentType", contentType)
	}
	q.Set("signature", l.signature(key, op, id, part, contentType, expires))

	return l.baseURL + "/" + key + "?" + q.Encode()
}

// Handler serves the URLs Presign, PresignPut and PresignPart issue, and unsigned reads
// of the public images/ prefix. Mount it at the path of baseURL with that
// prefix stripped.
func (l *Local) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		if validKey(key) != nil {
			http.Error(w, "invalid key", http.StatusBadRequest)
			return
		}

		q := r.URL.Query()
		if q.Get("signature") == "" && r.Method == http.MethodGet &&
			IsPublic(key) {
			l.serve(w, r, key)
			return
		}

		id := UploadID(q.Get("uploadId"))
		part, _ := strconv.Atoi(q.Get("partNumber"))
		expires, _ := strconv.ParseInt(q.Get("expires"), 10, 64)
		op := Operation(q.Get("op"))
		contentType := q.Get("contentType")

		want := l.signature(key, op, id, part, contentType, expires)
		if !hmac.Equal([]byte(want), []byte(q.Get("signature"))) ||
			string(op) != methodOp(r.Method) {
			http.Error(w, "signature does not match", http.StatusForbidden)
			return
		}
		if time.Now().Unix() > expires {
			http.Error(w, "url has expired", http.StatusForbidden)
			return
		}
		if contentType != "" && r.Header.Get("Content-Type") != contentType {
			http.Error(w, "content type does not match the signed one", http.StatusForbidden)
			return
		}

		switch {
		case op == OpGet:
			l.serve(w, r, key)
		case id != "":
			p, err := l.PutPart(r.Context(), key, id, part, r.Body)
			if err != nil {
				http.Error(w, err.Error(), statusFor(err))
				return
			}
			w.Header().Set("ETag", `"`+p.ETag+`"`)
		default:
			obj, err := l.Put(
				r.Context(),
				key,
				r.Body,
				PutOptions{ContentType: r.Header.Get("Content-Type"), Size: r.ContentLength},
			)
			if err != nil {
				http.Error(w, err.Error(), statusFor(err))
				return
			}
			w.Header().Set("ETag", `"`+obj.ETag+`"`)
		}
	})
}

func methodOp(method string) string {
	if method == http.MethodHead {
		return string(OpGet)
	}

	return method
}

func (l *Local) serve(w http.ResponseWriter, r *http.Request, key string) {
	f, obj, err := l.Get(r.Context(), key)
	if err != nil {
		http.Error(w, err.Error(), statusFor(err))
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", obj.ContentType)
	w.Header().Set("ETag", `"`+obj.ETag+`"`)
	http.ServeContent(w, r, filepath.Base(key), obj.LastModified, f.(io.ReadSeeker))
}

func statusFor(err error) int {
	if errors.Is(err, ErrNotFound) {
		return http.StatusNotFound
	}

	return http.StatusBadRequest
}

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}

	return fmt.Errorf("blob: %w", err)
}

// Close releases the store's directory handle.
func (l *Local) Close() error { return l.root.Close() }
