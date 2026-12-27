package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"

	agentboard "projectforge/modules/agentboard/store"
	"projectforge/modules/agentlens/store"
)

// savedFields runs "agentlens saved-fields". It prints which of the personalities and
// pictures that agentd once kept are in our database, in the form agentd asks for
// before it removes them. AgentLens may be running, also an older version.
func savedFields(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("saved-fields", flag.ContinueOnError)
	database := flags.String("db", defaultDatabase(), "SQLite database")
	if err := flags.Parse(args); err != nil {
		return err
	}
	pictures, err := store.CopiedPictures(context.Background(), *database)
	if err != nil {
		return err
	}
	saved := map[string]agentboard.Saved{}
	for agent, picture := range pictures {
		// A personality was copied when the profile was made. It may differ now,
		// because you change it here.
		saved[agent] = agentboard.Saved{Personality: true, Picture: picture}
	}
	return json.NewEncoder(out).Encode(saved)
}
