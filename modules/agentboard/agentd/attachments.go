package agentd

import (
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

const (
	maxFiles    = 10
	maxFileSize = 25 << 20
)

// attach copies files for a message, because senders often change or delete them
// afterwards. Either all files are copied or none.
func (d *Daemon) attach(paths []string) ([]*pb.Attachment, error) {
	if len(paths) > maxFiles {
		return nil, status.Errorf(codes.InvalidArgument, "a message can have at most %d files", maxFiles)
	}
	var attachments []*pb.Attachment
	for _, path := range paths {
		a, err := d.copyFile(path)
		if err != nil {
			d.discard(attachments)
			return nil, err
		}
		attachments = append(attachments, a)
	}
	return attachments, nil
}

// copyFile keeps the file's name, since agents judge a file by its extension.
// Each copy has its own directory.
func (d *Daemon) copyFile(path string) (*pb.Attachment, error) {
	if !filepath.IsAbs(path) {
		return nil, status.Errorf(codes.InvalidArgument, "file path %q is not absolute", path)
	}
	info, err := os.Stat(path) // Before opening, which would block on a pipe.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, status.Errorf(codes.NotFound, "no file %q", path)
	}
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "cannot read file: %v", err)
	}
	if !info.Mode().IsRegular() {
		return nil, status.Errorf(codes.InvalidArgument, "%q is not a regular file", path)
	}
	in, err := os.Open(path)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "cannot read file: %v", err)
	}
	defer in.Close()

	id := newID("f")
	a := &pb.Attachment{Id: id, Name: filepath.Base(path), Path: filepath.Join(d.files, id, filepath.Base(path))}
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o700); err != nil {
		return nil, err
	}
	if err := fill(a, in); err != nil {
		d.discard([]*pb.Attachment{a})
		return nil, err
	}
	return a, nil
}

// fill writes the copy and sets its size and type.
func fill(a *pb.Attachment, in io.Reader) error {
	out, err := os.OpenFile(a.Path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return err
	}
	defer out.Close()
	// The size is checked here because the file may still be growing.
	if a.Size, err = io.Copy(out, io.LimitReader(in, maxFileSize+1)); err != nil {
		return err
	}
	if a.Size > maxFileSize {
		return status.Errorf(codes.InvalidArgument, "file %q is larger than %d MB", a.Name, maxFileSize>>20)
	}
	head := make([]byte, 512)
	n, err := out.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return err
	}
	a.Type = mediaType(a.Name, head[:n])
	return out.Close()
}

// mediaType trusts the content where it is distinctive and the extension
// otherwise.
func mediaType(name string, head []byte) string {
	sniffed := http.DetectContentType(head)
	if sniffed != "application/octet-stream" && !strings.HasPrefix(sniffed, "text/") {
		return sniffed
	}
	if byName := mime.TypeByExtension(filepath.Ext(name)); byName != "" {
		return byName
	}
	return sniffed
}

// discardUnused removes copies that did not end up in the message, because it was
// refused (nil) or had been sent before.
func (d *Daemon) discardUnused(attachments []*pb.Attachment, m *pb.Message) {
	if len(attachments) > 0 && (len(m.GetAttachments()) == 0 || m.Attachments[0].Id != attachments[0].Id) {
		d.discard(attachments)
	}
}

func (d *Daemon) discard(attachments []*pb.Attachment) {
	for _, a := range attachments {
		os.RemoveAll(filepath.Dir(a.Path))
	}
}
