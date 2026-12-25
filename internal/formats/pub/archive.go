package pub

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"

	"gopkg.in/yaml.v3"
)

const (
	maxArchiveBytes = 100 << 20 // pub.dev's own limit
	// maxUnpackedBytes bounds what reading the pubspec may decompress.
	maxUnpackedBytes = 256 << 20
	maxPubspecBytes  = 128 << 10
	maxListingBytes  = 32 << 20
)

var (
	nameRe    = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,63}$`)
	versionOK = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
)

// readPubspec returns the pubspec.yaml at the root of a package archive.
func readPubspec(r io.Reader) (map[string]any, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("archive is not gzip-compressed: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(io.LimitReader(gz, maxUnpackedBytes))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("archive has no pubspec.yaml")
		}
		if err != nil {
			return nil, fmt.Errorf("archive is not a readable tar file: %w", err)
		}
		if path.Clean(hdr.Name) != "pubspec.yaml" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size > maxPubspecBytes {
			return nil, errors.New("pubspec.yaml is too large")
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("read pubspec.yaml: %w", err)
		}
		return decodePubspec(raw)
	}
}

// decodePubspec refuses YAML aliases: JSON writes every alias out in full, so a
// small file could expand to gigabytes. A pubspec has no use for them.
func decodePubspec(raw []byte) (map[string]any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("pubspec.yaml is not valid YAML: %w", err)
	}
	if hasAlias(&doc) {
		return nil, errors.New("pubspec.yaml: YAML aliases are not supported")
	}
	var spec map[string]any
	if err := doc.Decode(&spec); err != nil {
		return nil, fmt.Errorf("pubspec.yaml is not valid YAML: %w", err)
	}
	return spec, nil
}

func hasAlias(n *yaml.Node) bool {
	return n.Kind == yaml.AliasNode || slices.ContainsFunc(n.Content, hasAlias)
}

// identity validates the name and version a pubspec declares. Both end up in
// storage paths and URLs.
func identity(spec map[string]any) (name, version string, err error) {
	name, _ = spec["name"].(string)
	version, _ = spec["version"].(string)
	if !nameRe.MatchString(name) {
		return "", "", fmt.Errorf("pubspec.yaml: invalid package name %q", name)
	}
	if !versionOK.MatchString(version) {
		return "", "", fmt.Errorf("pubspec.yaml: invalid version %q", version)
	}
	return name, version, nil
}
