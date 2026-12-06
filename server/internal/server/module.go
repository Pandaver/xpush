package server

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxModuleBytes = 32 << 20

type moduleInfo struct {
	Source      string `json:"source"`
	Version     string `json:"version"`
	VersionCode int64  `json:"version_code"`
	Bytes       int64  `json:"bytes"`
	UpdatedAt   int64  `json:"updated_at"`
}

type moduleTemplate struct {
	info       moduleInfo
	archive    *zip.Reader
	properties []byte
	changelog  *zip.File
}

type moduleCache struct {
	path       string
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
	path, source := s.cfg.ModulePath, "data"
	file, err := os.Stat(path)
	if os.IsNotExist(err) {
		path, source = s.cfg.BuiltinModulePath, "builtin"
		file, err = os.Stat(path)
	}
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
	if path == c.path && c.file != nil && c.file.ModTime().Equal(file.ModTime()) && c.file.Size() == file.Size() &&
		c.file.Mode() == file.Mode() && os.SameFile(c.file, file) {
		return c.module
	}
	c.path, c.file, c.module = path, file, nil
	if file.Mode().IsRegular() && file.Size() <= maxModuleBytes {
		f, err := os.Open(path)
		if err == nil {
			defer f.Close()
			if opened, err := f.Stat(); err == nil && opened.Mode().IsRegular() && opened.Size() <= maxModuleBytes {
				c.file = opened
				c.module = readModule(f, opened)
				if c.module != nil {
					c.module.info.Source = source
				}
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
	var changelog *zip.File
	var rawBytes uint64
	seen := make(map[string]bool, len(archive.File))
	for _, entry := range archive.File {
		name := strings.TrimSuffix(entry.Name, "/")
		clean := path.Clean(entry.Name)
		if clean != name || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") ||
			path.IsAbs(entry.Name) || strings.Contains(entry.Name, `\`) || seen[clean] {
			return nil
		}
		seen[clean] = true
		// Copy uses raw streams. Reject truncated or overlapping payloads
		// that would let those streams exceed the size of the input archive.
		offset, err := entry.DataOffset()
		if err != nil || offset < 0 || offset > file.Size() || entry.CompressedSize64 > uint64(file.Size()-offset) ||
			entry.CompressedSize64 > uint64(len(data))-rawBytes {
			return nil
		}
		rawBytes += entry.CompressedSize64
		if entry.Name == "module.prop" {
			prop = entry
		} else if entry.Name == "changelog.md" {
			changelog = entry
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
	var clean bytes.Buffer
	for line := range strings.Lines(strings.ReplaceAll(string(properties), "\r\n", "\n")) {
		key, value, assigned := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if assigned && key == "updateJson" {
			continue
		}
		clean.WriteString(line)
		switch key {
		case "id":
			id = strings.TrimSpace(value)
		case "version":
			version = strings.TrimSpace(value)
		case "versionCode":
			code = strings.TrimSpace(value)
		}
	}
	versionCode, err := strconv.ParseInt(code, 10, 32)
	if id != "xpush" || version == "" || err != nil || versionCode < 1 {
		return nil
	}
	return &moduleTemplate{
		info:       moduleInfo{Version: version, VersionCode: versionCode, Bytes: file.Size(), UpdatedAt: file.ModTime().UnixMilli()},
		archive:    archive,
		properties: clean.Bytes(),
		changelog:  changelog,
	}
}

func (m *moduleTemplate) buildPackage(link *packageLink) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(int(m.info.Bytes))
	if err := m.writeZIP(&buf, link.updateJSON, link); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (m *moduleTemplate) writeZIP(dst io.Writer, updateJSON *string, link *packageLink) error {
	w := zip.NewWriter(dst)
	for _, entry := range m.archive.File {
		switch entry.Name {
		case "preset.toml":
			continue
		case "module.prop":
			if err := m.writeProperties(w, entry.FileHeader, updateJSON); err != nil {
				return err
			}
		default:
			if err := w.Copy(entry); err != nil {
				return err
			}
		}
	}
	if link != nil {
		if err := link.writePreset(w); err != nil {
			return err
		}
	}
	return w.Close()
}

func (m *moduleTemplate) writeProperties(w *zip.Writer, header zip.FileHeader, updateJSON *string) error {
	// Keep the original DOS timestamp and extended fields as encoded.
	header.Modified = time.Time{}
	dst, err := w.CreateHeader(&header)
	if err != nil {
		return err
	}
	if _, err := dst.Write(m.properties); err != nil || updateJSON == nil {
		return err
	}
	line := "updateJson=" + *updateJSON + "\n"
	if !bytes.HasSuffix(m.properties, []byte("\n")) {
		line = "\n" + line
	}
	_, err = io.WriteString(dst, line)
	return err
}

func (link *packageLink) writePreset(w *zip.Writer) error {
	header := &zip.FileHeader{Name: "preset.toml", Method: zip.Deflate, Modified: time.Now()}
	header.SetMode(0600)
	preset, err := w.CreateHeader(header)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(preset, "server = %q\ntoken = %q\n", link.server, link.token); err != nil {
		return err
	}
	if link.pin != nil {
		_, err = fmt.Fprintf(preset, "server_pin = %q\n", *link.pin)
	}
	return err
}
