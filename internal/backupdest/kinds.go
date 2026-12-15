// Package backupdest copies finished backup archives to off-machine storage
// and brings them back.
//
// It is the only place in the panel that imports rclone. Everything rclone
// needs arrives through Settings (non-secret options, secrets, a private state
// directory and a callback for refreshed OAuth tokens), so the package holds
// no global configuration, reads no rclone.conf, honours no RCLONE_*
// environment variables and has no idea what a game server is. A host that
// wants off-site copies supplies Settings and a file; that is the whole
// contract, which is what lets it move to another framework unchanged.
//
// Only a deliberately small set of backends is linked in (see backends.go).
package backupdest

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Field describes one setting of a destination kind. The panel renders its
// form from these and validates writes against them, so a kind's shape lives
// in exactly one place.
type Field struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Help     string   `json:"help,omitempty"`
	Secret   bool     `json:"secret,omitempty"`
	Required bool     `json:"required,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	Default  string   `json:"default,omitempty"`
	// Multiline renders as a textarea (keys, known_hosts lines).
	Multiline bool `json:"multiline,omitempty"`
	// Managed fields are written by the panel itself (an OAuth token, a
	// OneDrive drive id discovered after sign-in), never typed by hand.
	Managed bool `json:"managed,omitempty"`

	// obscure: rclone expects this value in its reversible "obscured" form.
	// It is stored in clear (in a 0600 file) and obscured only on the way in.
	obscure bool
}

// KindSpec is one destination type.
type KindSpec struct {
	Kind     string  `json:"kind"`
	Label    string  `json:"label"`
	PathHelp string  `json:"path_help"`
	OAuth    bool    `json:"oauth,omitempty"`
	Fields   []Field `json:"fields"`
}

const (
	KindLocal    = "local"
	KindSFTP     = "sftp"
	KindS3       = "s3"
	KindDrive    = "drive"
	KindOneDrive = "onedrive"
	KindDropbox  = "dropbox"
	KindWebDAV   = "webdav"
)

// S3Providers are the S3-compatible services offered by name. "Other" covers
// anything speaking the protocol with an explicit endpoint - Backblaze B2's
// S3 API included.
var S3Providers = []string{"AWS", "Cloudflare", "Wasabi", "Minio", "Hetzner", "Scaleway", "DigitalOcean", "Other"}

var oauthClientFields = []Field{
	{Key: "client_id", Label: "OAuth client ID", Help: "Recommended: your own client avoids the shared rclone client's rate limits. Leave blank to use rclone's."},
	{Key: "client_secret", Label: "OAuth client secret", Secret: true},
	{Key: "token", Label: "OAuth token", Secret: true, Managed: true},
}

var kindSpecs = []KindSpec{
	{
		Kind: KindLocal, Label: "Local or mounted folder",
		PathHelp: "Absolute path on the panel host, e.g. /mnt/nas/arcade-backups. Use a different disk from the panel's data directory.",
	},
	{
		Kind: KindSFTP, Label: "SFTP",
		PathHelp: "Folder on the SFTP server, e.g. backups/arcade (relative to the login directory) or /srv/backups.",
		Fields: []Field{
			{Key: "host", Label: "Host", Required: true},
			{Key: "port", Label: "Port", Default: "22"},
			{Key: "user", Label: "User", Required: true},
			{Key: "pass", Label: "Password", Secret: true, obscure: true},
			{Key: "key_pem", Label: "Private key (PEM)", Secret: true, Multiline: true, Help: "An unencrypted OpenSSH or PEM private key. Either this or a password."},
			{Key: "known_hosts", Label: "Pinned host key", Multiline: true, Help: "known_hosts line(s) for this server. Test connection shows the key the server presents so you can pin it."},
		},
	},
	{
		Kind: KindS3, Label: "S3-compatible (AWS, Cloudflare R2, Backblaze B2, Wasabi, MinIO)",
		PathHelp: "bucket/optional/prefix",
		Fields: []Field{
			{Key: "provider", Label: "Provider", Required: true, Choices: S3Providers, Default: "Other", Help: "Backblaze B2 and most others: Other, with the endpoint below."},
			{Key: "endpoint", Label: "Endpoint", Help: "Required for everything but AWS, e.g. https://<account>.r2.cloudflarestorage.com or https://s3.us-west-004.backblazeb2.com"},
			{Key: "region", Label: "Region", Help: "AWS region, or 'auto' for Cloudflare R2. Blank uses the provider default."},
			{Key: "access_key_id", Label: "Access key ID", Required: true},
			{Key: "secret_access_key", Label: "Secret access key", Secret: true, Required: true},
		},
	},
	{
		Kind: KindDrive, Label: "Google Drive", OAuth: true,
		PathHelp: "Folder in your Drive, e.g. arcade-backups",
		Fields: append(slices.Clone(oauthClientFields),
			Field{Key: "scope", Label: "Access", Choices: []string{"drive.file", "drive"}, Default: "drive.file",
				Help: "drive.file (recommended) only lets the panel see files it created itself."},
			Field{Key: "root_folder_id", Label: "Root folder ID", Help: "Optional: a folder ID to treat as the root."},
		),
	},
	{
		Kind: KindOneDrive, Label: "Microsoft OneDrive", OAuth: true,
		PathHelp: "Folder in your OneDrive, e.g. arcade-backups",
		Fields: append(slices.Clone(oauthClientFields),
			Field{Key: "drive_id", Label: "Drive ID", Managed: true},
			Field{Key: "drive_type", Label: "Drive type", Managed: true},
		),
	},
	{
		Kind: KindDropbox, Label: "Dropbox", OAuth: true,
		PathHelp: "Folder in your Dropbox, e.g. arcade-backups",
		Fields:   slices.Clone(oauthClientFields),
	},
	{
		Kind: KindWebDAV, Label: "WebDAV (Fylun Files, Nextcloud, ownCloud, others)",
		PathHelp: "Folder below the WebDAV URL, e.g. arcade-backups",
		Fields: []Field{
			{Key: "url", Label: "URL", Required: true, Help: "The WebDAV endpoint, e.g. https://files.example.com/remote.php/dav/files/me"},
			{Key: "vendor", Label: "Vendor", Choices: []string{"other", "nextcloud", "owncloud", "sharepoint", "sharepoint-ntlm", "fastmail", "rclone"}, Default: "other"},
			{Key: "user", Label: "User"},
			{Key: "pass", Label: "Password or app token", Secret: true, obscure: true},
			{Key: "bearer_token", Label: "Bearer token", Secret: true, Help: "Instead of user and password, for services that issue API tokens."},
		},
	},
}

// Kinds lists every supported destination type.
func Kinds() []KindSpec {
	out := make([]KindSpec, len(kindSpecs))
	for i, k := range kindSpecs {
		// Never nil: a kind without settings (local) is an empty list to
		// the UI, not null.
		k.Fields = append([]Field{}, k.Fields...)
		out[i] = k
	}
	return out
}

// Spec returns one kind's description.
func Spec(kind string) (KindSpec, bool) {
	for _, k := range kindSpecs {
		if k.Kind == kind {
			return k, true
		}
	}
	return KindSpec{}, false
}

func (k KindSpec) field(key string) (Field, bool) {
	for _, f := range k.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return Field{}, false
}

// SecretKeys lists the keys of a kind that are write-only.
func (k KindSpec) SecretKeys() []string {
	var out []string
	for _, f := range k.Fields {
		if f.Secret {
			out = append(out, f.Key)
		}
	}
	return out
}

// Settings is everything needed to reach one destination.
type Settings struct {
	// Name identifies the destination in rclone's own log lines. Never a
	// secret.
	Name string
	Kind string
	// Path is the folder (or bucket/prefix) inside the remote that this
	// destination owns.
	Path    string
	Options map[string]string
	Secrets map[string]string
	// StateDir is a private (0700) directory the package may write small
	// auxiliary files to, such as a pinned SFTP known_hosts file.
	StateDir string
	// OnSecretUpdate is called when the remote itself changes a secret -
	// an OAuth access token refreshed mid-transfer. The host must persist it,
	// or the next run starts from a token that may have been rotated away.
	OnSecretUpdate func(key, value string)
}

const maxOptionBytes = 16 << 10

// Validate checks a destination's settings without contacting it.
func Validate(s Settings) error {
	spec, ok := Spec(s.Kind)
	if !ok {
		return fmt.Errorf("unknown destination type %q", s.Kind)
	}
	if err := validatePath(s.Kind, s.Path); err != nil {
		return err
	}
	for key, value := range s.Options {
		f, ok := spec.field(key)
		if !ok || f.Secret {
			return fmt.Errorf("%s destinations have no setting %q", spec.Label, key)
		}
		if err := validateValue(f, value); err != nil {
			return err
		}
	}
	for key, value := range s.Secrets {
		f, ok := spec.field(key)
		if !ok || !f.Secret {
			return fmt.Errorf("%s destinations have no secret %q", spec.Label, key)
		}
		if err := validateValue(f, value); err != nil {
			return err
		}
	}
	for _, f := range spec.Fields {
		if !f.Required {
			continue
		}
		v := s.Options[f.Key]
		if f.Secret {
			v = s.Secrets[f.Key]
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s is required", f.Label)
		}
	}
	switch s.Kind {
	case KindSFTP:
		if p := s.Options["port"]; p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				return fmt.Errorf("port must be a number between 1 and 65535")
			}
		}
		if strings.ContainsAny(s.Options["host"], " /\\@") {
			return fmt.Errorf("host must be a hostname or address, without a user or path")
		}
	case KindS3:
		if s.Options["provider"] != "AWS" && strings.TrimSpace(s.Options["endpoint"]) == "" {
			return fmt.Errorf("an endpoint is required for %s", s.Options["provider"])
		}
		if e := s.Options["endpoint"]; e != "" {
			if err := validateHTTPURL(e, "endpoint"); err != nil {
				return err
			}
		}
	case KindWebDAV:
		if err := validateHTTPURL(s.Options["url"], "URL"); err != nil {
			return err
		}
	}
	return nil
}

func validateValue(f Field, v string) error {
	if len(v) > maxOptionBytes {
		return fmt.Errorf("%s is too long", f.Label)
	}
	if !f.Multiline && strings.ContainsAny(v, "\r\n\x00") {
		return fmt.Errorf("%s cannot contain line breaks", f.Label)
	}
	if strings.ContainsRune(v, 0) {
		return fmt.Errorf("%s cannot contain NUL bytes", f.Label)
	}
	if len(f.Choices) > 0 && v != "" && !slices.Contains(f.Choices, v) {
		return fmt.Errorf("%s must be one of %s", f.Label, strings.Join(f.Choices, ", "))
	}
	return nil
}

func validateHTTPURL(raw, label string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%s must be an http(s) URL without embedded credentials", label)
	}
	// rclone appends object paths to the URL as written, so a query string
	// ends up in front of every path ("/dav?token=x/arcade") - and whatever
	// it carries would be quoted in every connection error.
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("%s cannot carry a query string; use the credential fields instead", label)
	}
	return nil
}

func validatePath(kind, p string) error {
	if len(p) > 1024 || strings.ContainsAny(p, "\x00\r\n") {
		return fmt.Errorf("path is not valid")
	}
	if kind == KindLocal {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			return fmt.Errorf("a local destination needs an absolute, clean path other than /")
		}
		return nil
	}
	if kind == KindS3 && strings.Trim(p, "/") == "" {
		return fmt.Errorf("an S3 destination needs at least a bucket name")
	}
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg == ".." || seg == "." {
			return fmt.Errorf("path cannot contain . or .. segments")
		}
	}
	return nil
}

// joinRemote joins slash-separated remote path segments.
func joinRemote(elem ...string) string {
	return strings.TrimPrefix(path.Join(elem...), "/")
}
