package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMyPicture(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "lens.db")
	s := must[*Store](t)(Open(path))
	if id, p := must[string](t)(s.MyPictureID(ctx)), must[*Picture](t)(s.MyPicture(ctx)); id != "" || p != nil {
		t.Fatalf("picture of a new user: %q, %+v", id, p)
	}
	for _, id := range []string{"1", "2"} {
		if err := s.SetMyPicture(ctx, Picture{ID: id, Type: "image/png", Data: []byte("data " + id)}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s = must[*Store](t)(Open(path))
	defer s.Close()
	p := must[*Picture](t)(s.MyPicture(ctx))
	if id := must[string](t)(s.MyPictureID(ctx)); id != "2" || p.ID != "2" || p.Type != "image/png" || string(p.Data) != "data 2" {
		t.Fatalf("after two changes and a restart: %q, %+v", id, p)
	}
}
