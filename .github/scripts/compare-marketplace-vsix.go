//go:build ignore

package main

import (
	"archive/zip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"strings"
)

const (
	maxPackageBytes = 16 << 20
	maxPayloadBytes = 64 << 20
	maxMembers      = 1024
)

type memberFingerprint struct {
	mode   fs.FileMode
	digest [sha256.Size]byte
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: compare-marketplace-vsix EXPECTED.vsix MARKETPLACE.vsix")
		os.Exit(2)
	}

	if err := comparePackages(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "Marketplace VSIX verification failed:", err)
		os.Exit(1)
	}
}

func comparePackages(expected, published string) error {
	want, err := packageFingerprint(expected)
	if err != nil {
		return fmt.Errorf("release package: %w", err)
	}

	got, err := packageFingerprint(published)
	if err != nil {
		return fmt.Errorf("published package: %w", err)
	}

	if !maps.Equal(want, got) {
		return errors.New("published package differs from the release artifact")
	}

	return nil
}

// VSIX ZIP timestamps and member order can change when the same extension is
// built again. Compare every member and its mode without extracting anything.
func packageFingerprint(filename string) (map[string]memberFingerprint, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, errors.New("cannot open archive")
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPackageBytes {
		return nil, errors.New("invalid archive size or file type")
	}

	archive, err := zip.NewReader(file, info.Size())
	if err != nil || len(archive.File) > maxMembers {
		return nil, errors.New("invalid ZIP archive or member count")
	}

	members := make(map[string]memberFingerprint, len(archive.File))
	remaining := uint64(maxPayloadBytes)
	for _, member := range archive.File {
		if !member.Mode().IsRegular() || member.NonUTF8 || !fs.ValidPath(member.Name) ||
			member.Name == "." || strings.ContainsAny(member.Name, "\\\x00") {
			return nil, errors.New("invalid ZIP member path or type")
		}
		if _, present := members[member.Name]; present || member.UncompressedSize64 > remaining {
			return nil, errors.New("duplicate ZIP member or payload size limit exceeded")
		}

		fingerprint, err := fingerprintMember(member)
		if err != nil {
			return nil, err
		}
		members[member.Name] = fingerprint
		remaining -= member.UncompressedSize64
	}

	for _, required := range []string{"extension.vsixmanifest", "extension/package.json"} {
		if _, present := members[required]; !present {
			return nil, errors.New("VSIX manifest or package metadata is missing")
		}
	}

	return members, nil
}

func fingerprintMember(member *zip.File) (memberFingerprint, error) {
	reader, err := member.Open()
	if err != nil {
		return memberFingerprint{}, errors.New("cannot open ZIP member")
	}
	defer reader.Close()

	size := int64(member.UncompressedSize64)
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(reader, size+1))
	if err != nil || written != size {
		return memberFingerprint{}, errors.New("cannot read complete ZIP member")
	}

	return memberFingerprint{mode: member.Mode(), digest: [sha256.Size]byte(hash.Sum(nil))}, nil
}
