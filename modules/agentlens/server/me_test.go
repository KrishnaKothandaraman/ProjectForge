package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMyPicture(t *testing.T) {
	const path, png, gif = "/api/me/picture", "\x89PNG\r\n\x1a\n and more", "GIF89a and more"
	e := start(t)
	next := e.watch()
	if u := next("the state", func(u update) bool { return u.Type == "state" }); u.Me == nil || *u.Me != (Me{Name: "sam"}) {
		t.Fatalf("me before there is a picture = %+v", u.Me)
	}
	if code, _ := e.request("GET", path, ""); code != 404 {
		t.Errorf("GET without a picture = %d", code)
	}
	for body, want := range map[string]string{
		"":                               "request body",
		"<svg onload='x()'/>":            "PNG, JPEG, GIF or WebP",
		png + strings.Repeat("x", 2<<20): "2 MB",
	} {
		if code, answer := e.request("PUT", path, body, "Content-Type", "image/png"); code != 400 || !strings.Contains(answer, want) {
			t.Errorf("PUT of %d bytes = %d %s, want %q", len(body), code, answer, want)
		}
	}
	if code, _ := e.request("PUT", path, png, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Errorf("PUT from another website = %d", code)
	}

	seen := ""
	// The content decides the type, whatever the browser says.
	for body, mediaType := range map[string]string{png: "image/png", gif: "image/gif"} {
		code, answer := e.request("PUT", path, body, "Content-Type", "text/html")
		var me Me
		if err := json.Unmarshal([]byte(answer), &me); err != nil || code != 200 || me.Name != "sam" || me.Picture == "" || me.Picture == seen {
			t.Fatalf("PUT = %d %s", code, answer)
		}
		seen = me.Picture
		if u := next("the change", func(u update) bool { return u.Type == "me" }); u.Me == nil || *u.Me != me || !u.Connected {
			t.Errorf("event = %+v, want %+v", u, me)
		}
		for url, cache := range map[string]string{me.Picture: "private, max-age=31536000, immutable", path: "no-cache", path + "?v=old": "no-cache"} {
			resp, err := http.Get(e.url + url)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			h := resp.Header
			if resp.StatusCode != 200 || string(data) != body || h.Get("Content-Type") != mediaType || h.Get("Cache-Control") != cache || h.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("GET %s = %d %q %v", url, resp.StatusCode, data, h)
			}
		}
	}
	if u := e.watch()("the state", func(u update) bool { return u.Type == "state" }); u.Me == nil || u.Me.Picture != seen {
		t.Errorf("me for a new browser = %+v, want %s", u.Me, seen)
	}

	e.store.Close()
	for _, method := range []string{"GET", "PUT"} {
		if code, _ := e.request(method, path, png); code != 500 {
			t.Errorf("%s with a broken database = %d", method, code)
		}
	}
}
