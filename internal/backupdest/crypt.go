package backupdest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"filippo.io/age"
	"filippo.io/age/agessh"
)

// Encryption is optional age encryption of an archive on its way off the
// machine. Either public-key recipients or a passphrase; age itself refuses to
// combine a passphrase with any other recipient in one file, so a
// configuration asking for both is rejected rather than silently dropping one.
type Encryption struct {
	// Recipients are public keys: native X25519 (age1...), post-quantum
	// hybrid ML-KEM-768+X25519 (age1pq1...), and SSH ed25519/RSA public keys.
	// Plugin recipients (age1yubikey1... and friends) need an external binary
	// and are not supported.
	Recipients []string
	Passphrase string
}

// Identity is a decryption key; an alias so callers need not import age.
type Identity = age.Identity

// EncryptedSuffix marks an encrypted object.
const EncryptedSuffix = ".age"

// Enabled reports whether anything is configured.
func (e Encryption) Enabled() bool { return len(e.Recipients) > 0 || e.Passphrase != "" }

const maxRecipients = 64

// Validate parses every recipient and proves age will accept the set
// together - mixing post-quantum and classic recipients is refused by age at
// encryption time, and finding that out at 03:00 on the first scheduled run is
// the wrong moment.
func (e Encryption) Validate() error {
	if !e.Enabled() {
		return nil
	}
	recips, err := e.recipients()
	if err != nil {
		return err
	}
	w, err := age.Encrypt(io.Discard, recips...)
	if err != nil {
		return fmt.Errorf("age refused this recipient set: %w", err)
	}
	return w.Close()
}

func (e Encryption) recipients() ([]age.Recipient, error) {
	if e.Passphrase != "" && len(e.Recipients) > 0 {
		return nil, fmt.Errorf("age cannot combine a passphrase with public-key recipients in one file; choose one")
	}
	if e.Passphrase != "" {
		if len(e.Passphrase) < 12 {
			return nil, fmt.Errorf("an encryption passphrase needs at least 12 characters")
		}
		r, err := age.NewScryptRecipient(e.Passphrase)
		if err != nil {
			return nil, err
		}
		return []age.Recipient{r}, nil
	}
	if len(e.Recipients) > maxRecipients {
		return nil, fmt.Errorf("at most %d recipients", maxRecipients)
	}
	var out []age.Recipient
	for i, line := range e.Recipients {
		r, err := ParseRecipient(line)
		if err != nil {
			return nil, fmt.Errorf("recipient %d: %w", i+1, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// ParseRecipient accepts one public key in any form age itself accepts
// without plugins.
func ParseRecipient(s string) (age.Recipient, error) {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, "age1pq1"):
		return age.ParseHybridRecipient(s)
	case strings.HasPrefix(s, "age1"):
		r, err := age.ParseX25519Recipient(s)
		if err != nil {
			// Plugin recipients are age1<plugin>1...; they and a typo look
			// alike, so say both.
			return nil, fmt.Errorf("not a valid age1 recipient (plugin recipients such as age1yubikey need an external binary and are not supported)")
		}
		return r, nil
	case strings.HasPrefix(s, "ssh-ed25519 ") || strings.HasPrefix(s, "ssh-rsa "):
		return agessh.ParseRecipient(s)
	case strings.HasPrefix(s, "AGE-SECRET-KEY"):
		return nil, fmt.Errorf("that is a private key; paste the public recipient (age1...) instead")
	}
	return nil, fmt.Errorf("not a recognised age recipient (expected age1..., age1pq1..., ssh-ed25519 or ssh-rsa)")
}

// ParseIdentities turns operator-supplied decryption material into age
// identities: native and post-quantum secret keys (one per line, comments
// allowed), an unencrypted SSH private key in PEM form, and/or a passphrase.
// The text is never echoed back in an error.
func ParseIdentities(text, passphrase string) ([]age.Identity, error) {
	var ids []age.Identity
	text = strings.TrimSpace(text)
	if text != "" {
		if strings.HasPrefix(text, "-----BEGIN") {
			id, err := agessh.ParseIdentity([]byte(text))
			if err != nil {
				return nil, fmt.Errorf("the SSH private key could not be used (encrypted SSH keys are not supported)")
			}
			ids = append(ids, id)
		} else {
			parsed, err := age.ParseIdentities(strings.NewReader(text))
			if err != nil {
				return nil, fmt.Errorf("the identity could not be parsed: expected AGE-SECRET-KEY-1... or AGE-SECRET-KEY-PQ-1... lines")
			}
			ids = append(ids, parsed...)
		}
	}
	if passphrase != "" {
		id, err := age.NewScryptIdentity(passphrase)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("this backup is encrypted; supply the identity or passphrase that decrypts it")
	}
	return ids, nil
}

// age's payload is STREAM: 64 KiB plaintext chunks, each carrying a 16-byte
// Poly1305 tag, preceded by a 16-byte nonce. Only an empty payload has an
// empty chunk.
const (
	ageChunk    = 64 << 10
	ageTag      = 16
	ageNonceLen = 16
)

// encryptedPayloadSize is the exact byte count age writes after its header
// line block for a plaintext of n bytes (the nonce included).
func encryptedPayloadSize(n int64) int64 {
	chunks := (n + ageChunk - 1) / ageChunk
	if n == 0 {
		chunks = 1
	}
	return ageNonceLen + n + chunks*ageTag
}

// encryptStream returns a reader yielding the age encryption of src and its
// exact length, known before a byte of payload is produced - which is what
// lets multi-gigabyte encrypted uploads use the backends' chunked, resumable
// sized uploads instead of spooling a second copy to disk.
//
// The header is captured first (age writes it, and the nonce, inside
// Encrypt), so its length is measured rather than assumed. The caller must
// call stop when it is done reading, early or not, to release the encryptor.
func encryptStream(src io.Reader, n int64, enc Encryption) (r io.Reader, size int64, stop func(), err error) {
	recips, err := enc.recipients()
	if err != nil {
		return nil, 0, nil, err
	}
	sw := &switchWriter{w: &bytes.Buffer{}}
	wc, err := age.Encrypt(sw, recips...)
	if err != nil {
		return nil, 0, nil, err
	}
	header := sw.w.(*bytes.Buffer).Bytes()
	headerLen := int64(len(header)) - ageNonceLen
	if headerLen <= 0 {
		return nil, 0, nil, fmt.Errorf("age header was not written")
	}
	size = headerLen + encryptedPayloadSize(n)

	pr, pw := io.Pipe()
	sw.set(pw)
	done := make(chan struct{})
	go func() {
		defer close(done)
		copied, err := io.Copy(wc, src)
		if err == nil && copied != n {
			err = fmt.Errorf("archive changed size while it was being encrypted: %w", io.ErrUnexpectedEOF)
		}
		if err == nil {
			err = wc.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	stop = func() {
		_ = pr.CloseWithError(errors.New("upload finished"))
		<-done
	}
	return io.MultiReader(bytes.NewReader(header), pr), size, stop, nil
}

// switchWriter lets the age header land in a buffer and the payload in a pipe.
type switchWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *switchWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	w := s.w
	s.mu.Unlock()
	return w.Write(p)
}

func (s *switchWriter) set(w io.Writer) {
	s.mu.Lock()
	s.w = w
	s.mu.Unlock()
}
