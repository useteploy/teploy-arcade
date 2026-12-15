package backupdest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// HostKey is what an SSH server presented, for an operator to pin.
type HostKey struct {
	KnownHosts  string `json:"known_hosts"`
	Fingerprint string `json:"fingerprint"`
	Type        string `json:"type"`
}

var errGotKey = errors.New("host key captured")

// ScanHostKey connects far enough to read the server's host key and no
// further: no authentication is attempted, so nothing secret is offered to a
// server that has not been trusted yet.
func ScanHostKey(ctx context.Context, host, port string) (HostKey, error) {
	if port == "" {
		port = "22"
	}
	if _, err := strconv.Atoi(port); err != nil {
		return HostKey{}, fmt.Errorf("bad port")
	}
	addr := net.JoinHostPort(host, port)
	var got HostKey
	cfg := &ssh.ClientConfig{
		User: "arcade-hostkey-scan",
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			got = HostKey{
				KnownHosts:  knownhosts.Line([]string{knownhosts.Normalize(addr)}, key),
				Fingerprint: ssh.FingerprintSHA256(key),
				Type:        key.Type(),
			}
			return errGotKey
		},
		Timeout: 15 * time.Second,
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return HostKey{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	}
	_, _, _, err = ssh.NewClientConn(conn, addr, cfg)
	if got.KnownHosts != "" {
		return got, nil
	}
	if err == nil {
		err = fmt.Errorf("server presented no host key")
	}
	return HostKey{}, err
}

// IsHostKeyError reports whether an error is the SSH client refusing a host
// key it was told not to trust.
func IsHostKeyError(err error) bool {
	if err == nil {
		return false
	}
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "knownhosts:") || strings.Contains(s, "host key mismatch")
}
