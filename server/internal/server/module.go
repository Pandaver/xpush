package server

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxModuleBytes = 32 << 20

type moduleInfo struct {
	Version     string `json:"version"`
	VersionCode int64  `json:"version_code"`
	Bytes       int64  `json:"bytes"`
	UpdatedAt   int64  `json:"updated_at"`
}

type moduleTemplate struct {
	info    moduleInfo
	archive *zip.Reader
}

type moduleCache struct {
	mu         sync.Mutex
	file       os.FileInfo
	module     *moduleTemplate
	statFailed bool
}

// Cache immutable archive bytes together with their metadata, including a
// negative result for an invalid revision. Never cache personalized packages.
func (s *Server) moduleTemplate() *moduleTemplate {
	c := &s.template
	c.mu.Lock()
	defer c.mu.Unlock()
	file, err := os.Stat(s.cfg.ModulePath)
	if err != nil {
		c.file, c.module = nil, nil
		failed := !os.IsNotExist(err)
		if failed && !c.statFailed {
			s.log.Warn("module_template_invalid")
		}
		c.statFailed = failed
		return nil
	}
	c.statFailed = false
	if c.file != nil && c.file.ModTime().Equal(file.ModTime()) && c.file.Size() == file.Size() &&
		c.file.Mode() == file.Mode() && os.SameFile(c.file, file) {
		return c.module
	}
	c.file, c.module = file, nil
	if file.Mode().IsRegular() && file.Size() <= maxModuleBytes {
		f, err := os.Open(s.cfg.ModulePath)
		if err == nil {
			defer f.Close()
			if opened, err := f.Stat(); err == nil && opened.Mode().IsRegular() && opened.Size() <= maxModuleBytes {
				c.file = opened
				c.module = readModule(f, opened)
			}
		} else if os.IsNotExist(err) {
			return nil
		}
	}
	if c.module == nil {
		s.log.Warn("module_template_invalid")
	}
	return c.module
}

func readModule(f *os.File, file os.FileInfo) *moduleTemplate {
	data := make([]byte, file.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil
	}
	var prop *zip.File
	var rawBytes uint64
	for _, entry := range archive.File {
		// Copy uses raw streams. Reject truncated or overlapping payloads
		// that would let those streams exceed the size of the input archive.
		offset, err := entry.DataOffset()
		if err != nil || offset < 0 || offset > file.Size() || entry.CompressedSize64 > uint64(file.Size()-offset) ||
			entry.CompressedSize64 > uint64(len(data))-rawBytes {
			return nil
		}
		rawBytes += entry.CompressedSize64
		if entry.Name == "module.prop" {
			if prop != nil {
				return nil
			}
			prop = entry
		}
	}
	if prop == nil || prop.UncompressedSize64 > maxModuleBytes {
		return nil
	}
	r, err := prop.Open()
	if err != nil {
		return nil
	}
	defer r.Close()
	properties, err := io.ReadAll(io.LimitReader(r, maxModuleBytes+1))
	if err != nil || len(properties) > maxModuleBytes {
		return nil
	}
	var id, version, code string
	for line := range strings.SplitSeq(string(properties), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(key) {
		case "id":
			id = strings.TrimSpace(value)
		case "version":
			version = strings.TrimSpace(value)
		case "versionCode":
			code = strings.TrimSpace(value)
		}
	}
	versionCode, err := strconv.ParseInt(code, 10, 64)
	if id != "xpush" || version == "" || err != nil {
		return nil
	}
	return &moduleTemplate{
		info:    moduleInfo{Version: version, VersionCode: versionCode, Bytes: file.Size(), UpdatedAt: file.ModTime().UnixMilli()},
		archive: archive,
	}
}

func (m *moduleTemplate) build(server, token string, now time.Time) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(int(m.info.Bytes))
	w := zip.NewWriter(&buf)
	for _, entry := range m.archive.File {
		if entry.Name != "preset.toml" {
			if err := w.Copy(entry); err != nil {
				return nil, err
			}
		}
	}
	header := &zip.FileHeader{Name: "preset.toml", Method: zip.Deflate, Modified: now}
	header.SetMode(0600)
	preset, err := w.CreateHeader(header)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(preset, "server = %q\ntoken = %q\n", server, token); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
