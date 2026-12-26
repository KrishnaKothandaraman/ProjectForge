package agentd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/store"
)

const maxName = 100

// checkName returns a name without the space around it, or an error if no agent
// can have it. agentctl separates names with commas and drops a leading "@".
func checkName(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "", status.Error(codes.InvalidArgument, "name is required")
	case utf8.RuneCountInString(name) > maxName:
		return "", status.Errorf(codes.InvalidArgument, "a name can have at most %d characters", maxName)
	case name[0] == '@' || strings.Contains(name, ",") || strings.ContainsFunc(name, unicode.IsControl):
		return "", status.Error(codes.InvalidArgument, `a name must be on one line, without commas, and must not start with "@"`)
	}
	return name, nil
}

// nameTaken explains the error of a write that gave an agent this name.
func nameTaken(err error, name string) error {
	if errors.Is(err, store.ErrConflict) {
		return status.Errorf(codes.AlreadyExists, "an agent named %q already exists", name)
	}
	return err
}

// rename changes an agent's name and remembers the old one.
func rename(agent *pb.Agent, name string) {
	old := agent.Name
	agent.Name = name
	agent.FormerNames = slices.DeleteFunc(append(agent.FormerNames, old), func(former string) bool {
		return strings.EqualFold(former, name)
	})
}

func renamed(old, name string) string {
	return fmt.Sprintf("\n(Agent %q is now called %q.)", old, name)
}

// renames lists the former names that no agent has now. Sessions outlive a
// change of name, so an agent may know another one only by such a name.
func renames(agents []*pb.Agent) string {
	var b strings.Builder
	for _, a := range agents {
		for _, former := range a.FormerNames {
			if !slices.ContainsFunc(agents, func(b *pb.Agent) bool { return strings.EqualFold(b.Name, former) }) {
				b.WriteString(renamed(former, a.Name))
			}
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return b.String() + "\n"
}
