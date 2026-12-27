package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"

	"projectforge/modules/agentlens/store"
)

const (
	maxFiles = 10 // What agentd accepts.
	maxBody  = maxFiles*store.MaxFileSize + 1<<20
)

// post is a message as the browser sends it: as JSON, or as a form when it has
// files.
type post struct {
	Text     string `json:"text"`
	ThreadID string `json:"threadId"`
	// Todos are to-dos to hand over: their IDs, and the chats whose lists they are on.
	Todos []store.HandedItem `json:"todos"`
	files []store.Attachment
}

// requestError is a mistake in a request, for the user to see.
type requestError struct {
	status  int
	message string
}

func (e *requestError) Error() string { return e.message }

var errInvalid = &requestError{http.StatusBadRequest, "invalid request"}

// readPost reads a message and saves its files. When it fails, no file is left.
func (s *Server) readPost(w http.ResponseWriter, r *http.Request) (*post, error) {
	p := &post{}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "multipart/form-data" {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxText)).Decode(p); err != nil {
			return nil, errInvalid
		}
		return p, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	form, err := r.MultipartReader()
	if err != nil {
		return nil, errInvalid
	}
	if err := s.readForm(form, p); err != nil {
		s.store.DiscardFiles(p.files)
		// Browsers read the answer only after sending everything.
		io.Copy(io.Discard, r.Body)
		return nil, err
	}
	return p, nil
}

// readForm fills p from a form. Files go straight to disk.
func (s *Server) readForm(form *multipart.Reader, p *post) error {
	for {
		part, err := form.NextPart()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errInvalid
		}
		switch part.FormName() {
		case "text":
			p.Text, err = readField(part)
		case "threadId":
			p.ThreadID, err = readField(part)
		case "todos":
			var list string
			if list, err = readField(part); err == nil && json.Unmarshal([]byte(list), &p.Todos) != nil {
				err = errInvalid
			}
		case "file":
			err = s.readFile(part, p)
		}
		if err != nil {
			return err
		}
	}
}

func readField(part *multipart.Part) (string, error) {
	data, err := io.ReadAll(io.LimitReader(part, maxText+1)) // One more, so that postMessage refuses it.
	if err != nil {
		return "", errInvalid
	}
	return string(data), nil
}

func (s *Server) readFile(part *multipart.Part, p *post) error {
	if len(p.files) == maxFiles {
		return &requestError{http.StatusBadRequest, fmt.Sprintf("a message can have at most %d files", maxFiles)}
	}
	kind, _, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
	if err != nil {
		kind = "application/octet-stream"
	}
	source := &sourceReader{Reader: part}
	file, err := s.store.SaveFile(part.FileName(), kind, source)
	switch {
	case errors.Is(err, store.ErrFileTooLarge):
		return &requestError{http.StatusRequestEntityTooLarge, fmt.Sprintf("%q is larger than %d MB", file.Name, store.MaxFileSize>>20)}
	case source.failed:
		return errInvalid
	case err != nil:
		return err
	}
	p.files = append(p.files, file)
	return nil
}

// sourceReader tells a broken upload from a disk that cannot be written.
type sourceReader struct {
	io.Reader
	failed bool
}

func (r *sourceReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.failed = r.failed || err != nil && err != io.EOF
	return n, err
}

func respondPostError(w http.ResponseWriter, err error) {
	if mistake := (*requestError)(nil); errors.As(err, &mistake) {
		respondError(w, mistake.status, mistake.message)
		return
	}
	slog.Error("store message", "error", err)
	respondError(w, http.StatusInternalServerError, "could not store the message")
}
