package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"projectforge/modules/agentlens/store"
)

type upload struct{ name, kind, content string }

// form builds what a browser sends for a message with files.
func form(t *testing.T, fields map[string]string, files ...upload) (body, contentType string) {
	t.Helper()
	var buffer bytes.Buffer
	w := multipart.NewWriter(&buffer)
	for name, value := range fields {
		w.WriteField(name, value)
	}
	for _, f := range files {
		header := textproto.MIMEHeader{"Content-Disposition": {multipart.FileContentDisposition("file", f.name)}}
		if f.kind != "" {
			header.Set("Content-Type", f.kind)
		}
		part, err := w.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		part.Write([]byte(f.content))
	}
	w.Close()
	return buffer.String(), w.FormDataContentType()
}

func (e *env) upload(want int, fields map[string]string, files ...upload) (*store.Message, string) {
	e.t.Helper()
	body, kind := form(e.t, fields, files...)
	code, data := e.request("POST", "/api/conversations/a_chief/messages", body, "Content-Type", kind)
	if code != want {
		e.t.Fatalf("upload = %d %s, want %d", code, data, want)
	}
	m := &store.Message{}
	json.Unmarshal([]byte(data), m)
	return m, data
}

func TestSendFiles(t *testing.T) {
	e := start(t)
	next := e.watch()
	m, data := e.upload(201, map[string]string{"text": "look"}, upload{"shot.png", "image/png", "pixels"}, upload{"nötes.txt", "", "words"})
	if len(m.Attachments) != 2 || m.Attachments[0].Type != "image/png" || m.Attachments[0].Size != 6 ||
		m.Attachments[1].Name != "nötes.txt" || m.Attachments[1].Type != "application/octet-stream" || strings.Contains(data, "attachments/") {
		t.Fatalf("message = %s", data)
	}
	next("the message with files", func(u update) bool {
		return u.Type == "message" && u.Message.ID == m.ID && len(u.Message.Attachments) == 2 && u.Message.Status == store.Sent
	})
	sent := e.accepted(m)
	if sent.Text != "look" || len(sent.Attachments) != 2 || sent.Attachments[0].Name != "shot.png" || sent.Attachments[1].Size != 5 {
		t.Errorf("agentd got %+v", sent)
	}
	if code, data := e.request("GET", "/api/attachments/"+m.Attachments[0].ID, ""); code != 200 || data != "pixels" {
		t.Errorf("attachment = %d %s", code, data)
	}

	// Files alone will do, also in a thread and as what a thread is about.
	bare, _ := e.upload(201, map[string]string{"text": " "}, upload{"@plan.md", "text/markdown", "x"})
	if got := e.accepted(bare); got.Text != "" || len(got.Attachments) != 1 {
		t.Errorf("agentd got %+v", got)
	}
	reply, _ := e.upload(201, map[string]string{"text": "", "threadId": bare.ID}, upload{"b.txt", "text/plain", "y"})
	if got := e.accepted(reply); reply.ThreadID != bare.ID || !strings.Contains(got.Text, `from the operator: "plan.md"]`) || len(got.Attachments) != 1 {
		t.Errorf("agentd got %+v", got)
	}
}

func TestFilesSurviveRefusalAndOutage(t *testing.T) {
	e := start(t)
	e.grpc.Stop()
	waiting, _ := e.upload(201, map[string]string{"text": "later"}, upload{"a.txt", "text/plain", "kept"})
	e.listen()
	if got := e.accepted(waiting); len(got.Attachments) != 1 {
		t.Errorf("agentd got %+v", got)
	}
	e.agentd.mu.Lock()
	e.agentd.refuse = status.Error(codes.FailedPrecondition, "stopped")
	e.agentd.mu.Unlock()
	m, _ := e.upload(201, map[string]string{"text": "x"}, upload{"b.txt", "text/plain", "again"})
	e.untilStatus(m.ID, store.Failed)
	if code, data := e.request("GET", "/api/attachments/"+m.Attachments[0].ID, ""); code != 200 || data != "again" {
		t.Errorf("attachment = %d %s", code, data)
	}
}

func TestRefusedUploads(t *testing.T) {
	e := start(t)
	small := upload{"a.txt", "text/plain", "x"}
	var many []upload
	for range maxFiles + 1 {
		many = append(many, small)
	}
	text := map[string]string{"text": "x"}
	for want, send := range map[string]func() (*store.Message, string){
		"at most 10 files": func() (*store.Message, string) { return e.upload(400, text, many...) },
		`"big\" is larger than 25 MB`: func() (*store.Message, string) {
			return e.upload(413, text, small, upload{"big", "", strings.Repeat("x", store.MaxFileSize+1)}, small)
		},
		"text, a file or a to-do": func() (*store.Message, string) { return e.upload(400, map[string]string{"text": " "}) },
		"100,000": func() (*store.Message, string) {
			return e.upload(400, map[string]string{"text": strings.Repeat("x", maxText+1)}, small)
		},
		"no such thread": func() (*store.Message, string) { return e.upload(400, map[string]string{"threadId": "nope"}, small) },
	} {
		if _, data := send(); !strings.Contains(data, want) {
			t.Errorf("answer = %s, want %s", data, want)
		}
	}
	body, kind := form(t, text, small)
	for name, r := range map[string][2]string{
		"no boundary":        {body, "multipart/form-data"},
		"cut off in a file":  {body[:strings.Index(body, "\r\nx\r\n")+3], kind},
		"cut off in a field": {fmt.Sprintf("--b\r\nContent-Disposition: form-data; name=\"text\"\r\n\r\nhal"), "multipart/form-data; boundary=b"},
		"not a form":         {"hello", kind},
	} {
		if code, data := e.request("POST", "/api/conversations/a_chief/messages", r[0], "Content-Type", r[1]); code != 400 || !strings.Contains(data, "invalid request") {
			t.Errorf("%s = %d %s", name, code, data)
		}
	}
	if code, _ := e.request("POST", "/api/conversations/a_none/messages", body, "Content-Type", kind); code != http.StatusNotFound {
		t.Errorf("unknown chat = %d", code)
	}
	// Nothing was stored, and no file is left.
	probe, err := e.store.SaveFile("probe", "", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Dir(probe.Path))
	if left, err := os.ReadDir(dir); err != nil || len(left) != 1 || len(e.messages()) != 0 {
		t.Errorf("left %v, %v", left, err)
	}
	os.RemoveAll(dir)
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, data := e.upload(500, text, small); !strings.Contains(data, "could not store") {
		t.Errorf("answer = %s", data)
	}
}
