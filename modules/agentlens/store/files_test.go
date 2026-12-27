package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestFiles(t *testing.T) {
	ctx, s := context.Background(), open(t)
	a := must[Attachment](t)(s.SaveFile("shot.png", "image/png", strings.NewReader("bytes")))
	b := must[Attachment](t)(s.SaveFile("shot.png", "image/png", strings.NewReader("other")))
	m := must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Files: []Attachment{a, b}}))
	if len(m.Attachments) != 2 || m.Attachments[0].Name != "shot.png" || m.Attachments[0].Size != 5 {
		t.Errorf("message = %+v", m)
	}
	reply, _, err := s.AddReply(ctx, m, Draft{Text: "again", Files: []Attachment{a}})
	if err != nil || len(reply.Attachments) != 1 {
		t.Errorf("reply = %+v, %v", reply, err)
	}
	pending := must[[]*Message](t)(s.Pending(ctx))
	paths := must[[]string](t)(s.Paths(ctx, pending[0]))
	if len(paths) != 2 || paths[0] != a.Path || paths[1] != b.Path || !filepath.IsAbs(paths[0]) {
		t.Fatalf("paths = %v", paths)
	}
	if data := must[[]byte](t)(os.ReadFile(paths[1])); string(data) != "other" {
		t.Errorf("content = %s", data)
	}
	if _, err := s.Paths(ctx, &Message{Attachments: []Attachment{{ID: "u_none"}}}); err == nil {
		t.Error("found an unknown file")
	}
	s.DiscardFiles([]Attachment{a})
	if _, err := os.Stat(filepath.Dir(a.Path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file is still there: %v", err)
	}
}

func TestRefusedFilesLeaveNothing(t *testing.T) {
	s := open(t)
	exact := must[Attachment](t)(s.SaveFile("a", "", bytes.NewReader(make([]byte, MaxFileSize))))
	s.DiscardFiles([]Attachment{exact})
	if _, err := s.SaveFile("a", "", bytes.NewReader(make([]byte, MaxFileSize+1))); err != ErrFileTooLarge {
		t.Errorf("too large = %v", err)
	}
	if _, err := s.SaveFile("a", "", io.MultiReader(strings.NewReader("x"), iotest.ErrReader(errors.New("cut off")))); err == nil {
		t.Error("stored a broken upload")
	}
	if left := must[[]os.DirEntry](t)(os.ReadDir(s.files)); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	os.RemoveAll(s.files)
	if err := os.WriteFile(s.files, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveFile("a", "", strings.NewReader("x")); err == nil {
		t.Error("stored a file without a directory")
	}
}

func TestFileName(t *testing.T) {
	long := strings.Repeat("ä", 150)
	for in, want := range map[string]string{
		"notes v2 (1).md": "notes v2 (1).md",
		"":                "file",
		"..":              "file",
		"../../x":         "....x",
		"a\n<b>\x00.txt":  "a<b>.txt",
		"bad\xff.txt":     "bad.txt",
		long + ".png":     strings.Repeat("ä", 98) + ".png",
		"a." + long:       "a." + strings.Repeat("ä", 99),
	} {
		if got := fileName(in); got != want {
			t.Errorf("fileName(%q) = %q, want %q", in, got, want)
		}
	}
}
