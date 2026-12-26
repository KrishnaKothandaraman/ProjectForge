package launcher

import (
	"os"
	"os/exec"

	"projectforge/modules/todos"
)

// CreateTodo creates a todo and opens it in the user's editor.
func CreateTodo(todoDir string) error {
	todo, err := todos.At(todoDir).Create("", "")
	if err != nil {
		return err
	}
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	command := exec.Command(editor, todo.Path)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command.Run()
}
