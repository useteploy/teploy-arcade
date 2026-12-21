// Package releasesign verifies and produces teploy-arcade's dual-signed
// release manifests: an Ed25519 signature from the online CI publisher key
// and an ML-DSA-65 co-signature from an offline key.
//
// Adapted from github.com/useteploy/teploy-cli internal/releasesign (MIT,
// copyright 2026 Tyler) at 6aca90c1d2015de5005411950377a056ef184c8a. The
// CLI keeps that package internal, so it cannot be imported. Only this file
// is product-specific; the rest follows the CLI's design, minus the staging
// channel and the Windows archive checks Arcade does not need.
package releasesign

const (
	Product         = "teploy-arcade"
	ManifestSchema  = "teploy-arcade-manifest/v1"
	ManifestContext = "teploy-arcade-manifest-v1"
	// ChannelStable is the only channel; tags are vVERSION.
	ChannelStable = "stable"
	// ChecksumsFile is the signed checksum list GoReleaser writes.
	ChecksumsFile = "checksums.txt"

	binaryName = "teploy-arcade"
)

// archiveExtras are the files GoReleaser adds beside the binary.
var archiveExtras = map[string]bool{"README.md": true, "LICENSE": true, "CHANGELOG.md": true}

// ArchiveName is the release archive for os/arch, matching
// .goreleaser.yaml's name_template (deliberately without the version, so
// /releases/latest/download/ links work). The signed manifest binds the
// version instead.
func ArchiveName(os, arch string) string {
	return "teploy-arcade_" + os + "_" + arch + ".tar.gz"
}

// targets is the complete, ordered asset list a manifest signs: four
// archives and checksums.txt. The version is bound by the manifest itself.
func targets(string) []Target {
	var result []Target
	for _, os := range []string{"darwin", "linux"} {
		for _, arch := range []string{"amd64", "arm64"} {
			result = append(result, Target{Filename: ArchiveName(os, arch), OS: os, Arch: arch})
		}
	}
	return append(result, Target{Filename: ChecksumsFile})
}
