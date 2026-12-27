package server

import (
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"

	"projectforge/modules/agentlens/store"
)

const (
	chiefFace = "chief" // For the root agent.

	// The other built-in pictures are faces named EYES-MOUTH, in every combination.
	faceEyes   = "dots, happy, wink, big, stars, sleepy, side, glasses, shades"
	faceMouths = "smile, grin, smirk, tongue, oh, teeth, flat"
)

//go:embed faces/*.png
var faceFiles embed.FS

// faces are the built-in pictures by name. An ID contains a hash, so that browsers
// notice when a later version changes a picture.
var faces = sync.OnceValue(func() map[string]store.Picture {
	all := map[string]store.Picture{}
	entries, err := faceFiles.ReadDir("faces")
	if err != nil {
		panic(err) // They are part of the program.
	}
	for _, entry := range entries {
		data, err := faceFiles.ReadFile("faces/" + entry.Name())
		if err != nil {
			panic(err)
		}
		name := strings.TrimSuffix(entry.Name(), ".png")
		all[name] = store.Picture{ID: fmt.Sprintf("p_%s_%.4x", name, sha256.Sum256(data)), Type: "image/png", Data: data}
	}
	return all
})

// newFace returns the chief's face for the root agent, and for others one that the
// fewest have.
func (s *Server) newFace(ctx context.Context, root bool) (store.Picture, error) {
	if root {
		return faces()[chiefFace], nil
	}
	profiles, err := s.store.Profiles(ctx)
	if err != nil {
		return store.Picture{}, err
	}
	used := map[string]int{}
	for _, p := range profiles {
		used[p.PictureID]++
	}
	var free []store.Picture
	for name, face := range faces() {
		if name != chiefFace {
			free = append(free, face)
		}
	}
	rand.Shuffle(len(free), func(i, j int) { free[i], free[j] = free[j], free[i] })
	return slices.MinFunc(free, func(a, b store.Picture) int { return used[a.ID] - used[b.ID] }), nil
}
