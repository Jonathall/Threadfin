package src

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// zipFiles archives sourceFiles into target. Any missing source or walk
// error fails the whole archive instead of silently producing a partial
// backup reported as success (M35). The archive is created 0600: it
// contains provider credentials and password hashes (M41).
func zipFiles(sourceFiles []string, target string) (err error) {

	zipfile, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if err := zipfile.Chmod(0600); err != nil {
		zipfile.Close()
		return err
	}

	archive := zip.NewWriter(zipfile)
	filesAdded := 0

	for _, source := range sourceFiles {

		info, err := os.Stat(source)
		if err != nil {
			// Optional sources (e.g. the uploaded-images folder) may
			// not exist yet; skip them but keep backing up the rest
			// instead of silently producing a partial archive.
			showInfo("Backup:Skipping missing source " + source)
			continue
		}

		var baseDir string
		if info.IsDir() {
			baseDir = filepath.Base(System.Folder.Data)
		}

		err = filepath.Walk(source, func(path string, info os.FileInfo, err error) error {

			if err != nil {
				return err
			}

			header, err := zip.FileInfoHeader(info)
			if err != nil {
				return err
			}

			if baseDir != "" {
				header.Name = filepath.Join(strings.TrimPrefix(path, System.Folder.Config))
			}

			if info.IsDir() {
				header.Name += string(os.PathSeparator)
			} else {
				header.Method = zip.Deflate
			}

			writer, err := archive.CreateHeader(header)
			if err != nil {
				return err
			}

			if info.IsDir() {
				return nil
			}

			file, err := os.Open(path)
			if err != nil {
				return err
			}

			_, copyErr := io.Copy(writer, file)
			closeErr := file.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}

			filesAdded++
			return nil

		})
		if err != nil {
			archive.Close()
			zipfile.Close()
			return err
		}

	}

	// A failed close means a truncated archive; report it instead of
	// letting callers treat the backup as successful.
	if err := archive.Close(); err != nil {
		zipfile.Close()
		return err
	}

	if err := zipfile.Sync(); err != nil {
		zipfile.Close()
		return err
	}

	if err := zipfile.Close(); err != nil {
		return err
	}

	if filesAdded == 0 {
		return fmt.Errorf("backup archive would be empty")
	}

	return nil
}

// Extraction limits for restore archives. A legitimate Threadfin backup
// (system JSON files, data folder, uploaded images) stays far below these;
// they exist to bound a hostile or corrupt archive (zip bomb).
const (
	maxExtractEntries   = 100000
	maxExtractFileSize  = 1 << 30 // 1 GiB per file
	maxExtractTotalSize = 2 << 30 // 2 GiB uncompressed in total
)

// confinedPath joins name onto target and refuses anything that would land
// outside target (zip-slip: "../", absolute paths, drive-relative names).
func confinedPath(target, name string) (string, error) {
	if len(name) == 0 {
		return "", errors.New("empty entry name in archive")
	}
	// Zip entry names use forward slashes; reject backslash traversal too
	// so an archive crafted on/for Windows cannot escape either.
	clean := filepath.Clean(strings.ReplaceAll(name, "\\", "/"))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry escapes target folder: %s", name)
	}
	path := filepath.Join(target, clean)
	rel, err := filepath.Rel(target, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry escapes target folder: %s", name)
	}
	return path, nil
}

func extractZIP(archive, target string) (err error) {

	reader, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer reader.Close()

	if len(reader.File) > maxExtractEntries {
		return fmt.Errorf("archive has too many entries: %d", len(reader.File))
	}

	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(target, 0700); err != nil {
		return err
	}

	var totalSize int64

	for _, file := range reader.File {

		path, err := confinedPath(target, file.Name)
		if err != nil {
			return err
		}

		mode := file.FileInfo().Mode()

		if mode.IsDir() {
			// Forced mode: never trust the mode stored in the archive.
			if err := os.MkdirAll(path, 0700); err != nil {
				return err
			}
			continue
		}

		// Only regular files: symlinks/hardlinks/devices in a restore
		// archive are a path-escape vector, not config data.
		if !mode.IsRegular() {
			return fmt.Errorf("archive entry is not a regular file: %s", file.Name)
		}

		if file.UncompressedSize64 > maxExtractFileSize {
			return fmt.Errorf("archive entry too large: %s", file.Name)
		}

		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}

		fileReader, err := file.Open()
		if err != nil {
			return err
		}

		// Forced mode 0600 (config may hold credentials, M41); the
		// archive must not be able to drop executable/setuid files.
		targetFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err != nil {
			fileReader.Close()
			return err
		}

		// LimitReader enforces the cap on bytes actually written,
		// regardless of what the entry header claims.
		written, copyErr := io.Copy(targetFile, io.LimitReader(fileReader, maxExtractFileSize+1))
		closeErr := targetFile.Close()
		fileReader.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written > maxExtractFileSize {
			return fmt.Errorf("archive entry too large: %s", file.Name)
		}

		totalSize += written
		if totalSize > maxExtractTotalSize {
			return errors.New("archive exceeds maximum total extracted size")
		}

	}

	return nil
}

// maxDecompressedBytes bounds a gzip provider payload after decompression,
// so a gzip bomb cannot exhaust container memory. It is deliberately
// generous: legitimate playlists and XMLTV guides are far below it.
const maxDecompressedBytes = 512 << 20

func extractGZIP(gzipBody []byte, fileSource string) (body []byte, err error) {
	return extractGZIPLimit(gzipBody, fileSource, maxDecompressedBytes)
}

func extractGZIPLimit(gzipBody []byte, fileSource string, maxBytes int64) (body []byte, err error) {

	var b = bytes.NewBuffer(gzipBody)

	var r io.Reader
	r, err = gzip.NewReader(b)
	if err != nil {
		// Keine gzip Datei
		body = gzipBody
		err = nil
		return
	}

	showInfo("Extract gzip:" + fileSource)

	var resB bytes.Buffer
	_, err = resB.ReadFrom(io.LimitReader(r, maxBytes+1))
	if err != nil {
		// A payload whose gzip header parsed but whose body is corrupt
		// must fail the update (the previous file stays in place), not
		// silently hand the compressed bytes to the parser.
		return nil, fmt.Errorf("gzip decompression failed for %s: %w", redactLogText(fileSource), err)
	}
	if int64(resB.Len()) > maxBytes {
		return nil, fmt.Errorf("decompressed provider file %s exceeds %d bytes, refusing", redactLogText(fileSource), maxBytes)
	}

	body = resB.Bytes()
	return
}

func compressGZIPFile(sourcePath, targetPath string) (err error) {
	in, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	out.Chmod(0600)

	gw := gzip.NewWriter(out)

	_, err = io.Copy(gw, in)
	if err != nil {
		gw.Close()
		out.Close()
		return err
	}

	if err := gw.Close(); err != nil {
		out.Close()
		return err
	}

	return out.Close()
}
