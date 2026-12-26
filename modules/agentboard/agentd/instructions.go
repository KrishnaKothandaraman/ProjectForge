package agentd

import (
	"context"
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// Instructions from outside: programs on top of agentd use them to tell agents what
// agentd itself does not know.

const maxInstructions = 50_000 // characters

func checkInstructions(text string) (string, error) {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > maxInstructions {
		return "", status.Errorf(codes.InvalidArgument, "instructions can have at most %d characters", maxInstructions)
	}
	return text, nil
}

func (d *Daemon) SetSharedInstructions(ctx context.Context, req *pb.SetSharedInstructionsRequest) (*pb.SetSharedInstructionsResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.operatorOnly(ctx); err != nil {
		return nil, err
	}
	text, err := checkInstructions(req.Text)
	if err != nil {
		return nil, err
	}
	if text == d.shared {
		return &pb.SetSharedInstructionsResponse{}, nil
	}
	agents, err := d.store.Agents(ctx, false)
	if err != nil {
		return nil, err
	}
	if err := d.write(ctx, func(tx *txn) error { return tx.PutSharedInstructions(tx.ctx, text) }); err != nil {
		return nil, err
	}
	d.shared = text
	for _, agent := range agents {
		if p := d.live[agent.Id]; p != nil {
			p.stale = true
			d.unloadStale(p, agent)
		}
	}
	return &pb.SetSharedInstructionsResponse{}, nil
}
