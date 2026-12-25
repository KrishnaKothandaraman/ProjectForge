package subcommand

import "context"

// Option is one item shown in the fzf dropdown.
type Option struct {
	ID          string
	Label       string
	Description string
}

// SubCommand is the lifecycle implemented by every launcher plugin.
type SubCommand interface {
	Prefix() string
	Name() string
	Complete(context.Context, string) ([]Option, error)
	Preview(context.Context, Option) (string, error)
	Run(context.Context, Option) error
	Kill(context.Context, Option) error
}

type Factory func() SubCommand
