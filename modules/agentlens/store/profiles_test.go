package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestProfiles(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "lens.db")
	s := must[*Store](t)(Open(path))
	if p := must[*Profile](t)(s.Profile(ctx, "")); !reflect.DeepEqual(p, &Profile{CallNames: []string{}}) {
		t.Errorf("a new user's profile = %+v", p)
	}
	if p, picture := must[*Profile](t)(s.Profile(ctx, "a_1")), must[*Picture](t)(s.Picture(ctx, "")); p != nil || picture != nil {
		t.Errorf("without any: %+v, %+v", p, picture)
	}
	want := &Profile{AgentID: "a_1", Name: "Fox", CallNames: []string{"Foxy"}, Description: "sly", Personality: "dry", BirthDate: "2020-02-29"}
	for _, err := range []error{
		s.PutProfile(ctx, &Profile{AgentID: "a_1", Name: "Old"}),
		s.SetPicture(ctx, "a_1", Picture{ID: "1", Type: "image/gif", Data: []byte("old")}),
		s.SetPicture(ctx, "a_1", Picture{ID: "2", Type: "image/png", Data: []byte("new")}),
		s.PutProfile(ctx, want), // Keeps the picture.
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s = must[*Store](t)(Open(path))
	defer s.Close()
	want.PictureID = "2"
	if all := must[map[string]*Profile](t)(s.Profiles(ctx)); len(all) != 2 || !reflect.DeepEqual(all["a_1"], want) {
		t.Errorf("after a restart: %+v", all["a_1"])
	}
	if p := must[*Picture](t)(s.Picture(ctx, "a_1")); p.ID != "2" || p.Type != "image/png" || string(p.Data) != "new" {
		t.Errorf("picture = %+v", p)
	}
}

func TestUpgradeToProfiles(t *testing.T) {
	ctx := context.Background()
	for _, insert := range []string{"", `INSERT INTO my_picture VALUES (1, 'p', 'image/png', 'data');`} {
		path := filepath.Join(t.TempDir(), "lens.db")
		s := must[*Store](t)(Open(path))
		if _, err := s.db.Exec(undoProfiles + insert + `PRAGMA user_version = 7`); err != nil {
			t.Fatal(err)
		}
		s.Close()
		s = must[*Store](t)(Open(path))
		p, picture := must[*Profile](t)(s.Profile(ctx, "")), must[*Picture](t)(s.Picture(ctx, ""))
		if had := insert != ""; p == nil || had != (picture != nil) || had && (p.PictureID != "p" || string(picture.Data) != "data") {
			t.Errorf("after %q: %+v, %+v", insert, p, picture)
		}
		s.Close()
	}
}
