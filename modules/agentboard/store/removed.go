package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Agents once had a personality and a picture. Programs on top of agentd keep such
// things themselves now. Databases from before may still have the values, and saving
// an agent would lose them. So agentd opens such a database only if a file next to it
// says that another program has them, and then removes them.

// SavedFields is the name of that file. It has a JSON object with a Saved by agent ID.
const SavedFields = "saved-fields.json"

// Saved says which removed fields of an agent another program has.
type Saved struct {
	Personality bool   `json:"personality,omitempty"`
	Picture     string `json:"picture,omitempty"` // ID of the picture.
}

// CheckRemoved returns an error if opening the database would fail because file does
// not account for all values of removed fields. It changes nothing, and agentd may be
// running.
func CheckRemoved(ctx context.Context, database, file string) error {
	if _, err := os.Stat(database); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	db, err := sql.Open("sqlite", fileURL(database)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = removed(ctx, db, file)
	return err
}

// dropRemoved deletes the values of removed fields.
func dropRemoved(ctx context.Context, q querier, file string) error {
	ids, err := removed(ctx, q, file)
	for _, id := range ids {
		if err == nil {
			_, err = q.ExecContext(ctx, `UPDATE agents SET data = json_remove(data, '$.personality', '$.picture') WHERE id = ?`, id)
		}
	}
	return err
}

// removed returns the agents that have values in removed fields, or an error if file
// does not account for all of them.
func removed(ctx context.Context, q querier, file string) (ids []string, err error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, name, coalesce(data ->> '$.personality', ''), coalesce(data ->> '$.picture.id', ''), coalesce(data ->> '$.picture.path', '')
		FROM agents WHERE json_type(data, '$.personality') IS NOT NULL OR json_type(data, '$.picture') IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var saved map[string]Saved
	var missing []string
	for rows.Next() {
		var id, name, personality, picture, path string
		if err := rows.Scan(&id, &name, &personality, &picture, &path); err != nil {
			return nil, err
		}
		if saved == nil {
			if saved, err = readSaved(file); err != nil {
				return nil, err
			}
		}
		ids = append(ids, id)
		if personality != "" && !saved[id].Personality {
			missing = append(missing, fmt.Sprintf("the personality of %s (%s)", name, id))
		}
		if saved[id].Picture != picture {
			// Without its file, there is no picture to lose.
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				missing = append(missing, fmt.Sprintf("the picture of %s (%s)", name, id))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("agentd no longer keeps personalities and pictures, and %s does not say that another program has %s. Nothing was changed. "+
			"Start the previous version of agentd until the program that uses them has copied them", file, strings.Join(missing, ", "))
	}
	return ids, nil
}

func readSaved(file string) (map[string]Saved, error) {
	saved := map[string]Saved{}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return saved, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	return saved, nil
}

func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath()}).String()
}

func savedFile(database string) string { return filepath.Join(filepath.Dir(database), SavedFields) }
