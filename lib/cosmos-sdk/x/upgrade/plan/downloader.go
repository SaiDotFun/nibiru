package plan

import (
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
)

// DownloadUpgrade downloads the given url into the provided directory and ensures it's valid.
// The provided url must contain a checksum parameter that matches the file being downloaded.
// If this returns nil, the download was successful, and {dstRoot}/bin/{daemonName} is a regular executable file.
// This is an opinionated directory structure that corresponds with Cosmovisor requirements.
// If the url is not an archive, it is downloaded and saved to {dstRoot}/bin/{daemonName}.
// If the url is an archive, it is downloaded and unpacked to {dstRoot}.
//
//	If the archive does not contain a /bin/{daemonName} file, then this will attempt to move /{daemonName} to /bin/{daemonName}.
//	If the archive does not contain either /bin/{daemonName} or /{daemonName}, an error is returned.
//
// Note: Because a checksum is required, this function cannot be used to download non-archive directories.
// If dstRoot already exists, some or all of its contents might be updated.
func DownloadUpgrade(dstRoot, url, daemonName string) error {
	if err := ValidateIsURLWithChecksum(url); err != nil {
		return err
	}
	data, err := fetchWithChecksum(url)
	if err != nil {
		return err
	}
	target := filepath.Join(dstRoot, "bin", daemonName)
	kind := archiveKind(url)
	if kind == "" {
		if err := writeFile(target, data, 0o755); err != nil {
			return err
		}
		return EnsureBinary(target)
	}
	entries, err := readArchive(kind, data)
	if err != nil {
		return fmt.Errorf("could not unpack archive from url \"%s\": %w", url, err)
	}
	// An archive holding exactly one file is that binary, whatever its name.
	if len(entries) == 1 {
		if err := writeFile(target, entries[0].body, 0o755); err != nil {
			return err
		}
		return EnsureBinary(target)
	}
	return downloadUpgradeAsArchive(dstRoot, url, daemonName, entries)
}

// downloadUpgradeAsArchive tries to download the given url as an archive.
// The archive is unpacked and saved in dstDir.
// If the archive contains /{daemonName} and not /bin/{daemonName}, then /{daemonName} will be moved to /bin/{daemonName}.
// If this returns nil, the download was successful, and {dstDir}/bin/{daemonName} is a regular executable file.
func downloadUpgradeAsArchive(dstDir, url, daemonName string, entries []archiveEntry) error {
	if err := writeArchive(dstDir, entries); err != nil {
		return err
	}

	// If bin/{daemonName} exists, we're done.
	dstDirBinFile := filepath.Join(dstDir, "bin", daemonName)
	err := EnsureBinary(dstDirBinFile)
	if err == nil {
		return nil
	}

	// Otherwise, check for a root {daemonName} file and move it to the bin/ directory if found.
	dstDirFile := filepath.Join(dstDir, daemonName)
	err = EnsureBinary(dstDirFile)
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(dstDirBinFile), 0o755); err != nil {
			return err
		}
		err = os.Rename(dstDirFile, dstDirBinFile)
		if err != nil {
			return fmt.Errorf("could not move %s to the bin directory: %w", daemonName, err)
		}
		return nil
	}

	return fmt.Errorf("url \"%s\" result does not contain a bin/%s or %s file", url, daemonName, daemonName)
}

// EnsureBinary checks that the given file exists as a regular file and is executable.
// An error is returned if:
//   - The file does not exist.
//   - The path exists, but is one of: Dir, Symlink, NamedPipe, Socket, Device, CharDevice, or Irregular.
//   - The file exists, is not executable by all three of User, Group, and Other, and cannot be made executable.
func EnsureBinary(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		_, f := filepath.Split(path)
		return fmt.Errorf("%s is not a regular file", f)
	}
	// Make sure all executable bits are set.
	oldMode := info.Mode().Perm()
	newMode := oldMode | 0o111 // Set the three execute bits to on (a+x).
	if oldMode != newMode {
		return os.Chmod(path, newMode)
	}
	return nil
}

// DownloadURLWithChecksum gets the contents of the given url, ensuring the checksum is correct.
// The provided url must contain a checksum parameter that matches the file being downloaded.
// If there isn't an error, the content returned by the url will be returned as a string.
// Returns an error if:
//   - The url is not a URL or does not contain a checksum parameter.
//   - Downloading the URL fails.
//   - The checksum does not match what is returned by the URL.
//   - The URL does not return a regular file.
//   - The downloaded file is empty or only whitespace.
func DownloadURLWithChecksum(url string) (string, error) {
	if err := ValidateIsURLWithChecksum(url); err != nil {
		return "", err
	}
	data, err := fetchWithChecksum(url)
	if err != nil {
		return "", fmt.Errorf("could not download url \"%s\": %w", url, err)
	}
	tempFileStr := strings.TrimSpace(string(data))
	if len(tempFileStr) == 0 {
		return "", fmt.Errorf("no content returned by \"%s\"", url)
	}
	return tempFileStr, nil
}

// ValidateIsURLWithChecksum checks that the given string is a url and contains a checksum query parameter.
func ValidateIsURLWithChecksum(urlStr string) error {
	url, err := neturl.Parse(urlStr)
	if err != nil {
		return err
	}
	if len(url.Query().Get("checksum")) == 0 {
		return errors.New("missing checksum query parameter")
	}
	return nil
}
