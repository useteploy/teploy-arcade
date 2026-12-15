package backupdest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
)

// Object is one file on a destination. Name is relative to the destination's
// own root (its configured path).
type Object struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	ModTime   int64  `json:"mod_time"`
	Encrypted bool   `json:"encrypted"`
}

// Remote is an opened destination. Close releases its connections.
type Remote struct {
	f    fs.Fs
	kind string
	// localRoot is the destination folder of a local destination, whose
	// folders and files the panel makes private itself (see privateLocal).
	localRoot string
	// Whole-transfer retries, on top of rclone's own per-request retries and
	// per-chunk resumption. Fields so a test can shrink them.
	Attempts int
	Backoff  time.Duration
}

// ErrHostKeyNotPinned is returned for an SFTP destination with no pinned host
// key. The panel never connects to an SSH server it cannot authenticate: an
// unverified host key hands the archive, and the password, to whoever answers.
var ErrHostKeyNotPinned = errors.New("this SFTP destination has no pinned host key; run Test connection and pin the key the server presents")

// Open connects to a destination.
func Open(ctx context.Context, s Settings) (_ *Remote, err error) {
	defer func() { err = clean(err) }()
	if err := Validate(s); err != nil {
		return nil, err
	}
	ri, err := fs.Find(s.Kind)
	if err != nil {
		return nil, fmt.Errorf("destination type %q is not built into this panel", s.Kind)
	}
	m, err := buildConfig(s, ri)
	if err != nil {
		return nil, err
	}
	root := s.Path
	if s.Kind != KindLocal && s.Kind != KindSFTP {
		root = strings.Trim(root, "/")
	}
	f, err := ri.NewFs(ctx, "arcade-"+s.Name, root, m)
	if errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("the destination path names a file, not a folder")
	}
	if err != nil {
		return nil, fmt.Errorf("could not open the destination: %w", err)
	}
	r := &Remote{f: f, kind: s.Kind, Attempts: 3, Backoff: 15 * time.Second}
	if s.Kind == KindLocal {
		r.localRoot = s.Path
	}
	return r, nil
}

// privateLocalDir creates a local destination's folder for dir owner-only
// before anything is written into it. rclone's local backend creates
// folders 0777 and files 0666 (less the umask), so on a shared mount a copy
// of a world would be readable by every user, while the archive it copies is
// 0600 in a 0700 data directory. Folders that already exist are left alone:
// the operator owns the destination root.
func (r *Remote) privateLocalDir(dir string) error {
	if r.localRoot == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(r.localRoot, filepath.FromSlash(dir)), 0o700); err != nil {
		return fmt.Errorf("could not create the destination folder: %w", err)
	}
	return nil
}

// privateLocalFile narrows a finished local copy to 0600. Best effort: some
// mounted filesystems (CIFS, FAT) do not keep modes, and their mount options
// decide instead.
func (r *Remote) privateLocalFile(remote string) {
	if r.localRoot != "" {
		_ = os.Chmod(filepath.Join(r.localRoot, filepath.FromSlash(remote)), 0o600)
	}
}

// Close releases pooled connections (SFTP keeps some open).
func (r *Remote) Close() {
	if r == nil || r.f == nil {
		return
	}
	if do := r.f.Features().Shutdown; do != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = do(ctx)
	}
}

// configStore is the only configuration rclone sees: no rclone.conf, no
// environment. Secret updates made by the backend itself (OAuth refresh) are
// handed to the host to persist.
type configStore struct {
	mu      sync.Mutex
	vals    map[string]string
	secrets map[string]bool
	onSet   func(key, value string)
}

func (c *configStore) Get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.vals[key]
	return v, ok
}

func (c *configStore) Set(key, value string) {
	c.mu.Lock()
	c.vals[key] = value
	persist := c.secrets[key] && c.onSet != nil
	c.mu.Unlock()
	if persist {
		c.onSet(key, value)
	}
}

// optionDefaults supplies rclone's own defaults for everything not set. A
// bare configmap leaves unset options at Go zero values - a zero S3 chunk
// size, a zero timeout - which is not what any backend was tested with.
type optionDefaults struct{ opts fs.Options }

func (d optionDefaults) Get(key string) (string, bool) {
	o := d.opts.Get(key)
	if o == nil {
		return "", false
	}
	return o.String(), true
}

func buildConfig(s Settings, ri *fs.RegInfo) (*configmap.Map, error) {
	spec, _ := Spec(s.Kind)
	store := &configStore{vals: map[string]string{}, secrets: map[string]bool{}, onSet: s.OnSecretUpdate}
	for _, f := range spec.Fields {
		v := s.Options[f.Key]
		if f.Secret {
			v = s.Secrets[f.Key]
			store.secrets[f.Key] = true
		}
		if v == "" {
			continue
		}
		if f.obscure {
			o, err := obscure.Obscure(v)
			if err != nil {
				return nil, err
			}
			v = o
		}
		store.vals[f.Key] = v
	}
	switch s.Kind {
	case KindSFTP:
		delete(store.vals, "known_hosts")
		hosts := strings.TrimSpace(s.Options["known_hosts"])
		if hosts == "" {
			return nil, ErrHostKeyNotPinned
		}
		if s.StateDir == "" {
			return nil, fmt.Errorf("no private state directory for the pinned host key")
		}
		file, err := writePrivate(s.StateDir, "sftp-"+safeName(s.Name)+".known_hosts", []byte(hosts+"\n"))
		if err != nil {
			return nil, err
		}
		store.vals["known_hosts_file"] = file
		// The remote shell is probed with `echo`; that is harmless, but
		// hash commands then run on the server - keep them, they are what
		// verifies an upload on SFTP.
	case KindS3:
		store.vals["env_auth"] = "false"
	case KindDrive:
		if store.vals["scope"] == "" {
			store.vals["scope"] = "drive.file"
		}
	}
	m := configmap.New()
	m.AddGetter(store, configmap.PriorityNormal)
	m.AddSetter(store)
	m.AddGetter(optionDefaults{ri.Options}, configmap.PriorityDefault)
	return m, nil
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "dest"
	}
	return b.String()
}

// writePrivate writes a 0600 file atomically in a 0700 directory.
func writePrivate(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".arcade-tmp-dest-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	final := filepath.Join(dir, name)
	if err := os.Rename(tmp, final); err != nil {
		return "", err
	}
	return final, nil
}

func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return hex.EncodeToString(b[:])
}

// partialMarker names an upload still in flight on backends where a file is
// visible while being written. Listings and retention never treat one as a
// backup.
const partialMarker = ".arcade-partial-"

// IsPartial reports whether a name is an in-flight upload.
func IsPartial(name string) bool { return strings.Contains(path.Base(name), partialMarker) }

// useTempName reports whether uploads should land under a temporary name and
// be renamed into place. Object stores (S3, Drive, OneDrive, Dropbox) only
// publish an object once it is complete; a filesystem-like remote shows a
// half-written file under its final name, which a restore listing would offer.
func (r *Remote) useTempName() bool {
	ft := r.f.Features()
	return ft.Move != nil && (ft.PartialUploads || r.kind == KindWebDAV)
}

// Upload copies size bytes from src to dir/name, encrypting when enc is
// enabled (the name then gains EncryptedSuffix). It returns only after the
// object is visible on the destination with the expected size and, where the
// backend reports one, a matching hash.
//
// src is read through an io.ReaderAt so a failed attempt can start over
// without the caller rewinding anything; nothing is spooled to local disk.
func (r *Remote) Upload(ctx context.Context, dir, name string, src io.ReaderAt, size int64, modTime time.Time, enc Encryption) (_ Object, err error) {
	defer func() { err = clean(err) }()
	if enc.Enabled() {
		name += EncryptedSuffix
	}
	remote := joinRemote(dir, name)
	if err := r.privateLocalDir(dir); err != nil {
		return Object{}, err
	}
	attempts := max(r.Attempts, 1)
	backoff := r.Backoff
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		obj, err := r.uploadOnce(ctx, remote, src, size, modTime, enc)
		if err == nil {
			return obj, nil
		}
		lastErr = err
		if ctx.Err() != nil || attempt == attempts {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff *= 2
	}
	if ctx.Err() != nil {
		return Object{}, fmt.Errorf("upload cancelled: %w", errors.Join(ctx.Err(), lastErr))
	}
	return Object{}, lastErr
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (r *Remote) uploadOnce(ctx context.Context, remote string, src io.ReaderAt, size int64, modTime time.Time, enc Encryption) (Object, error) {
	var body io.Reader = io.NewSectionReader(src, 0, size)
	total := size
	if enc.Enabled() {
		er, encSize, stop, err := encryptStream(body, size, enc)
		if err != nil {
			return Object{}, err
		}
		defer stop()
		body, total = er, encSize
	}
	hashType := r.f.Hashes().GetOne()
	hasher, err := hash.NewMultiHasherTypes(hash.NewHashSet(hashType))
	if err != nil {
		hasher, _ = hash.NewMultiHasherTypes(hash.NewHashSet())
	}
	counted := &countingReader{r: io.TeeReader(body, hasher)}

	target := remote
	if r.useTempName() {
		target = remote + partialMarker + randomSuffix()
	}
	info := object.NewStaticObjectInfo(target, modTime, total, true, nil, r.f)
	obj, err := r.f.Put(ctx, counted, info)
	if err != nil {
		r.removeQuietly(target)
		return Object{}, fmt.Errorf("upload failed: %w", err)
	}
	if counted.n != total {
		r.removeQuietly(target)
		return Object{}, fmt.Errorf("upload sent %d of %d bytes", counted.n, total)
	}
	sums := hasher.Sums()
	if _, err := r.verify(ctx, target, total, sums); err != nil {
		r.removeQuietly(target)
		return Object{}, err
	}
	if target != remote {
		moved, err := r.f.Features().Move(ctx, obj, remote)
		if err != nil {
			r.removeQuietly(target)
			return Object{}, fmt.Errorf("could not move the finished upload into place: %w", err)
		}
		_ = moved
	}
	r.privateLocalFile(remote)
	final, err := r.verify(ctx, remote, total, sums)
	if err != nil {
		return Object{}, err
	}
	return objectOf(ctx, final), nil
}

// verify re-reads the object's metadata from the destination: it exists, its
// size is exactly what was sent, and any hash the backend knows matches the
// one computed over the bytes sent.
func (r *Remote) verify(ctx context.Context, remote string, size int64, sums map[hash.Type]string) (fs.Object, error) {
	o, err := r.f.NewObject(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("upload could not be verified: the object is not visible on the destination: %w", err)
	}
	if o.Size() != size {
		return nil, fmt.Errorf("upload could not be verified: destination reports %d bytes, %d were sent", o.Size(), size)
	}
	for t, want := range sums {
		if t == hash.None || want == "" {
			continue
		}
		got, err := o.Hash(ctx, t)
		if err != nil || got == "" {
			continue // the backend cannot report this hash for this object
		}
		if !strings.EqualFold(got, want) {
			return nil, fmt.Errorf("upload could not be verified: %s mismatch", t)
		}
	}
	return o, nil
}

func (r *Remote) removeQuietly(remote string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if o, err := r.f.NewObject(ctx, remote); err == nil {
		_ = o.Remove(ctx)
	}
}

func objectOf(ctx context.Context, o fs.Object) Object {
	return Object{
		Name: o.Remote(), Size: o.Size(), ModTime: o.ModTime(ctx).Unix(),
		Encrypted: strings.HasSuffix(o.Remote(), EncryptedSuffix),
	}
}

// List returns the objects and sub-folders directly inside dir. A folder that
// does not exist yet is empty, not an error.
func (r *Remote) List(ctx context.Context, dir string) (_ []Object, _ []string, err error) {
	defer func() { err = clean(err) }()
	entries, err := r.f.List(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var objs []Object
	var dirs []string
	for _, e := range entries {
		switch x := e.(type) {
		case fs.Object:
			objs = append(objs, objectOf(ctx, x))
		case fs.Directory:
			dirs = append(dirs, x.Remote())
		}
	}
	return objs, dirs, nil
}

// Delete removes one object.
func (r *Remote) Delete(ctx context.Context, name string) (err error) {
	defer func() { err = clean(err) }()
	o, err := r.f.NewObject(ctx, name)
	if err != nil {
		return err
	}
	return o.Remove(ctx)
}

// Prune keeps the newest keep objects in dir that ours accepts, ordered by
// name (backup names start with their timestamp), and deletes the rest.
//
// It refuses outright unless verified - the copy just uploaded - is visible in
// the listing with its verified size: the precondition for deleting an old
// copy is a new one that demonstrably exists. verified itself is never a
// deletion candidate, so a clock that moved backwards cannot prune the newest
// upload in favour of older, later-named ones. keep <= 0 keeps everything.
//
// Stale in-flight uploads of this panel's own (older than a day) are swept
// here too: they are not backups and nothing else will remove them.
func (r *Remote) Prune(ctx context.Context, dir string, keep int, verified Object, ours func(name string) bool) (_ []string, err error) {
	defer func() { err = clean(err) }()
	if keep <= 0 {
		return nil, nil
	}
	objs, _, err := r.List(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("retention skipped, listing failed: %w", err)
	}
	found := false
	var candidates []Object
	for _, o := range objs {
		if o.Name == verified.Name {
			found = o.Size == verified.Size
			continue
		}
		if IsPartial(o.Name) {
			if time.Since(time.Unix(o.ModTime, 0)) > 24*time.Hour {
				_ = r.Delete(ctx, o.Name)
			}
			continue
		}
		if ours(path.Base(o.Name)) {
			candidates = append(candidates, o)
		}
	}
	if !found {
		return nil, fmt.Errorf("retention skipped: the new copy %s is not visible with its verified size", verified.Name)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name > candidates[j].Name })
	var deleted []string
	var errs []error
	for _, o := range candidates[min(keep-1, len(candidates)):] {
		if err := r.Delete(ctx, o.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", o.Name, err))
			continue
		}
		deleted = append(deleted, o.Name)
	}
	return deleted, errors.Join(errs...)
}

// Download streams dir/name into dst, decrypting with ids when the object is
// encrypted. A dropped connection resumes from the byte it reached instead of
// starting over. The raw byte count must equal the object's size and, where
// the backend reports one, the hash must match.
func (r *Remote) Download(ctx context.Context, name string, dst io.Writer, ids []age.Identity) (_ int64, err error) {
	defer func() { err = clean(err) }()
	o, err := r.f.NewObject(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("no such backup on the destination: %w", err)
	}
	src := &reopenReader{ctx: ctx, obj: o, attempts: 5}
	defer src.Close()
	hashType := r.f.Hashes().GetOne()
	hasher, err := hash.NewMultiHasherTypes(hash.NewHashSet(hashType))
	if err != nil {
		hasher, _ = hash.NewMultiHasherTypes(hash.NewHashSet())
	}
	raw := io.TeeReader(src, hasher)
	var plain io.Reader = raw
	if strings.HasSuffix(name, EncryptedSuffix) {
		if len(ids) == 0 {
			return 0, fmt.Errorf("this backup is encrypted; supply the identity or passphrase that decrypts it")
		}
		plain, err = age.Decrypt(raw, ids...)
		if err != nil {
			var noMatch *age.NoIdentityMatchError
			if errors.As(err, &noMatch) {
				return 0, fmt.Errorf("none of the supplied keys can decrypt this backup")
			}
			return 0, fmt.Errorf("could not decrypt this backup: %w", err)
		}
	}
	n, err := io.Copy(dst, plain)
	if err != nil {
		return n, fmt.Errorf("download failed: %w", err)
	}
	// Anything after the payload is drained so the size and hash checks see
	// the whole object.
	if _, err := io.Copy(io.Discard, raw); err != nil {
		return n, fmt.Errorf("download failed: %w", err)
	}
	if src.n != o.Size() {
		return n, fmt.Errorf("download incomplete: %d of %d bytes", src.n, o.Size())
	}
	for t, want := range hasher.Sums() {
		if t == hash.None || want == "" {
			continue
		}
		if got, err := o.Hash(ctx, t); err == nil && got != "" && !strings.EqualFold(got, want) {
			return n, fmt.Errorf("download corrupt: %s mismatch", t)
		}
	}
	return n, nil
}

// reopenDelay is the pause before reopening a dropped download; a variable
// so tests need not wait for it.
var reopenDelay = 2 * time.Second

// reopenReader resumes a dropped download at the offset it had reached.
type reopenReader struct {
	ctx      context.Context
	obj      fs.Object
	rc       io.ReadCloser
	n        int64
	attempts int
}

func (r *reopenReader) Read(p []byte) (int, error) {
	for {
		if r.rc == nil {
			var opts []fs.OpenOption
			if r.n > 0 {
				opts = append(opts, &fs.SeekOption{Offset: r.n})
			}
			rc, err := r.obj.Open(r.ctx, opts...)
			if err != nil {
				if r.attempts > 0 && r.ctx.Err() == nil {
					r.attempts--
					select {
					case <-r.ctx.Done():
					case <-time.After(reopenDelay):
					}
					continue
				}
				return 0, err
			}
			r.rc = rc
		}
		n, err := r.rc.Read(p)
		r.n += int64(n)
		if err == nil || err == io.EOF || n > 0 {
			if err != nil && err != io.EOF && n > 0 {
				err = nil // surface the bytes; the error recurs on the next read
			}
			return n, err
		}
		_ = r.rc.Close()
		r.rc = nil
		if r.attempts <= 0 || r.ctx.Err() != nil {
			return 0, err
		}
		r.attempts--
	}
}

func (r *reopenReader) Close() {
	if r.rc != nil {
		_ = r.rc.Close()
	}
}

// ProbeName is the prefix of the file Test connection writes and removes.
const ProbeName = ".arcade-probe-"

// Probe proves the destination works end to end: the folder can be created,
// a small file written, listed with its size, read back byte-for-byte, and
// deleted.
func (r *Remote) Probe(ctx context.Context) (err error) {
	defer func() { err = clean(err) }()
	if err := r.privateLocalDir(""); err != nil {
		return err
	}
	_ = r.f.Mkdir(ctx, "") // some credentials cannot create buckets; Put will say if it matters
	data := make([]byte, 4096)
	if _, err := rand.Read(data); err != nil {
		return err
	}
	name := ProbeName + randomSuffix()
	saved := r.Attempts
	r.Attempts = 1
	obj, err := r.Upload(ctx, "", name, bytes.NewReader(data), int64(len(data)), time.Now(), Encryption{})
	r.Attempts = saved
	if err != nil {
		return fmt.Errorf("write test failed: %w", err)
	}
	var back bytes.Buffer
	if _, err := r.Download(ctx, obj.Name, &back, nil); err != nil {
		_ = r.Delete(ctx, obj.Name)
		return fmt.Errorf("read-back test failed: %w", err)
	}
	if !bytes.Equal(back.Bytes(), data) {
		_ = r.Delete(ctx, obj.Name)
		return fmt.Errorf("read-back test failed: the bytes read differ from the bytes written")
	}
	if err := r.Delete(ctx, obj.Name); err != nil {
		return fmt.Errorf("delete test failed (the probe file %s may remain): %w", obj.Name, err)
	}
	return nil
}
