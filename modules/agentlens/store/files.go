package store

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxFileSize is what agentd accepts.
const MaxFileSize = 25 << 20

var ErrFileTooLarge = errors.New("the file is too large")

// SaveFile stores a file that the user is about to send. The copy stays, for the
// chat and for a message that has to wait for agentd.
func (s *Store) SaveFile(name, mediaType string, in io.Reader) (Attachment, error) {
	a := Attachment{ID: newID("u_"), Name: fileName(name), Type: mediaType}
	a.Path = filepath.Join(s.files, a.ID, a.Name)
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o700); err != nil {
		return a, err
	}
	err := func() error {
		out, err := os.OpenFile(a.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
		if err != nil {
			return err
		}
		defer out.Close()
		if a.Size, err = io.Copy(out, io.LimitReader(in, MaxFileSize+1)); err != nil {
			return err
		}
		if a.Size > MaxFileSize {
			return ErrFileTooLarge
		}
		return out.Close()
	}()
	if err != nil {
		s.DiscardFiles([]Attachment{a})
	}
	return a, err
}

// DiscardFiles removes saved files that did not become part of a message.
func (s *Store) DiscardFiles(files []Attachment) {
	for _, a := range files {
		os.RemoveAll(filepath.Join(s.files, a.ID))
	}
}

// fileName makes a name from a browser safe for a file and for an agent's prompt.
// It keeps the extension, by which agents judge a file.
func fileName(name string) string {
	const limit = 200 // Bytes. File systems allow 255.
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	if len(name) > limit {
		extension := filepath.Ext(name)
		if len(extension) > 20 {
			extension = ""
		}
		end := limit - len(extension)
		for !utf8.RuneStart(name[end]) {
			end--
		}
		name = name[:end] + extension
	}
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}

// Paths returns where the files of a message are.
func (s *Store) Paths(ctx context.Context, m *Message) ([]string, error) {
	var paths []string
	for _, a := range m.Attachments {
		var path string
		if err := s.db.QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = ?`, a.ID).Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}
