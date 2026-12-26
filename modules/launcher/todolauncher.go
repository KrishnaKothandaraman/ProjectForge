package launcher

import (
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

func agentsHome() string {
	if value := os.Getenv("AGENTS_HOME"); value != "" {
		return value
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents")
}

func randomID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	values := make([]byte, 5)
	if _, err := rand.Read(values); err != nil {
		return "", err
	}
	for index, value := range values {
		values[index] = alphabet[int(value)%len(alphabet)]
	}
	return string(values), nil
}

func CreateTodo(todoDir string) error {
	if todoDir == "" {
		todoDir = filepath.Join(agentsHome(), "todos")
	}
	if err := os.MkdirAll(todoDir, 0o755); err != nil {
		return err
	}
	for attempt := 0; attempt < 20; attempt++ {
		id, err := randomID()
		if err != nil {
			return err
		}
		path := filepath.Join(todoDir, id+".md")
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, _ = file.WriteString("---\nid: " + id + "\ntitle: \ntype: build\nstatus: open\ncreated_at: \n---\n\n# Agenda\n\n")
		if err := file.Close(); err != nil {
			return err
		}
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "vi"
		}
		command := exec.Command(editor, path)
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		return command.Run()
	}
	return errors.New("could not allocate a unique todo ID")
}
