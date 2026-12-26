package agentd

import (
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

const (
	maxPictureSize = 2 << 20
	maxPersonality = 10_000 // characters
	chiefPicture   = "chief"

	// The built-in pictures are faces named EYES-MOUTH, in every combination.
	pictureEyes   = "dots, happy, wink, big, stars, sleepy, side, glasses, shades"
	pictureMouths = "smile, grin, smirk, tongue, oh, teeth, flat"
)

//go:embed pictures/*.png
var pictureFiles embed.FS

var pictureTypes = map[string]string{
	"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp",
}

// unpackPictures writes the built-in pictures to d.pictures, because clients read
// pictures by path. The ID contains a hash, so that a client which caches by ID
// notices when a later version of agentd changes a picture.
func (d *Daemon) unpackPictures() error {
	if err := os.MkdirAll(d.pictures, 0o700); err != nil {
		return err
	}
	d.builtIn = map[string]*pb.Picture{}
	entries, err := fs.ReadDir(pictureFiles, "pictures")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		data, err := pictureFiles.ReadFile("pictures/" + entry.Name())
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(entry.Name(), ".png")
		id := fmt.Sprintf("p_%s_%.4x", name, sha256.Sum256(data))
		p := &pb.Picture{Id: id, Name: name, Type: "image/png", Path: filepath.Join(d.pictures, id+".png")}
		if err := writePicture(p.Path, data); err != nil {
			return err
		}
		d.builtIn[name] = p
	}
	return nil
}

// writePicture never leaves a half-written file under the final name.
func writePicture(path string, data []byte) error {
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

// pictureNames are the pictures that anyone may get. The chief's is not one.
func (d *Daemon) pictureNames() []string {
	var names []string
	for name := range d.builtIn {
		if name != chiefPicture {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// assignPicture gives an agent the picture that the fewest others have.
func (d *Daemon) assignPicture(tx *txn, agent *pb.Agent) error {
	if agent.ParentId == "" {
		agent.Picture = d.builtIn[chiefPicture]
		return nil
	}
	agents, err := tx.Agents(tx.ctx, false)
	if err != nil {
		return err
	}
	used := map[string]int{}
	for _, a := range agents {
		used[a.Picture.GetName()]++
	}
	names := d.pictureNames()
	rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	agent.Picture = d.builtIn[slices.MinFunc(names, func(a, b string) int { return used[a] - used[b] })]
	return nil
}

func (d *Daemon) newPicture(req *pb.SetPictureRequest) (*pb.Picture, error) {
	if req.GetData() == nil {
		p := d.builtIn[strings.ToLower(strings.TrimSpace(req.GetName()))]
		if p == nil {
			return nil, status.Errorf(codes.InvalidArgument, "no picture named %q; choose EYES-MOUTH, such as shades-grin, or send an image file. Eyes: %s. Mouths: %s",
				req.GetName(), pictureEyes, pictureMouths)
		}
		return p, nil
	}
	if len(req.GetData()) > maxPictureSize {
		return nil, status.Errorf(codes.InvalidArgument, "a picture can have at most %d MB", maxPictureSize>>20)
	}
	mediaType := http.DetectContentType(req.GetData())
	extension := pictureTypes[mediaType]
	if extension == "" {
		return nil, status.Error(codes.InvalidArgument, "a picture must be a PNG, JPEG, GIF or WebP image")
	}
	id := newID("p")
	p := &pb.Picture{Id: id, Type: mediaType, Path: filepath.Join(d.pictures, id+extension)}
	return p, writePicture(p.Path, req.GetData())
}

// discardPicture removes a file that no agent uses any more. Built-in ones stay.
func discardPicture(p *pb.Picture) {
	if p != nil && p.Name == "" {
		os.Remove(p.Path)
	}
}

func (d *Daemon) SetPicture(ctx context.Context, req *pb.SetPictureRequest) (*pb.SetPictureResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	if agent == nil || agent.Id != req.AgentId {
		if agent, err = d.managed(ctx, req.AgentId); err != nil {
			return nil, err
		}
	}
	old := agent.Picture
	if agent.Picture, err = d.newPicture(req); err != nil {
		return nil, err
	}
	if err := d.write(ctx, func(tx *txn) error { return tx.saveAgent(agent) }); err != nil {
		discardPicture(agent.Picture)
		return nil, err
	}
	discardPicture(old)
	return &pb.SetPictureResponse{Agent: agent}, nil
}

func (d *Daemon) UpdateAgent(ctx context.Context, req *pb.UpdateAgentRequest) (*pb.UpdateAgentResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.managed(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	changed := false
	if req.Personality != nil {
		personality := strings.TrimSpace(*req.Personality)
		if utf8.RuneCountInString(personality) > maxPersonality {
			return nil, status.Errorf(codes.InvalidArgument, "a personality can have at most %d characters", maxPersonality)
		}
		changed = personality != agent.Personality
		agent.Personality = personality
	}
	if req.BudgetUsd != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		if err := checkBudget(*req.BudgetUsd); err != nil {
			return nil, err
		}
		changed = changed || *req.BudgetUsd != agent.Config.GetBudgetUsd()
		agent.Config.BudgetUsd = req.BudgetUsd
	}
	if req.ResetSpent {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		changed = changed || spent(agent) > 0
		agent.CostUsdAtReset = agent.Usage.GetCostUsd()
	}
	if req.ExtraInstructions != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		text, err := checkInstructions(*req.ExtraInstructions)
		if err != nil {
			return nil, err
		}
		changed = changed || agent.ExtraInstructions == nil || text != *agent.ExtraInstructions
		agent.ExtraInstructions = &text
	}
	oldName := agent.Name
	if req.Name != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		name, err := checkName(*req.Name)
		if err != nil {
			return nil, err
		}
		changed = changed || name != oldName
		rename(agent, name)
	}
	if !changed {
		return &pb.UpdateAgentResponse{Agent: agent}, nil
	}
	if err := d.write(ctx, func(tx *txn) error { return d.applyBudget(tx, agent) }); err != nil {
		return nil, nameTaken(err, agent.Name)
	}
	if !strings.EqualFold(oldName, agent.Name) {
		for _, p := range d.live {
			p.news += renamed(oldName, agent.Name)
		}
	}
	if p := d.live[agent.Id]; p != nil {
		p.stale = true
		d.unloadStale(p, agent)
	}
	d.pump()
	return &pb.UpdateAgentResponse{Agent: agent}, nil
}

// spent is the cost that counts against an agent's budget.
func spent(agent *pb.Agent) float64 { return agent.Usage.GetCostUsd() - agent.CostUsdAtReset }

// costLimit is the total cost at which an agent's budget is spent.
func costLimit(agent *pb.Agent) float64 { return agent.CostUsdAtReset + agent.Config.GetBudgetUsd() }

// applyBudget saves an agent, and stops or resumes it as its budget demands. A
// running turn goes on; its end checks the budget again.
func (d *Daemon) applyBudget(tx *txn, agent *pb.Agent) error {
	exhausted := agent.Usage.GetCostUsd() >= costLimit(agent)
	switch agent.State {
	case pb.AgentState_AGENT_STATE_IDLE, pb.AgentState_AGENT_STATE_FAILED:
		if exhausted {
			return d.stopForBudget(tx, agent)
		}
	case pb.AgentState_AGENT_STATE_STOPPED:
		if !exhausted && agent.StateReason == budgetReason {
			agent.State, agent.StateReason = pb.AgentState_AGENT_STATE_IDLE, ""
		}
	}
	return tx.saveAgent(agent)
}

func (d *Daemon) stopForBudget(tx *txn, agent *pb.Agent) error {
	if err := d.halt(tx, agent, budgetReason); err != nil {
		return err
	}
	return tx.notifyParent(agent, "was stopped because it spent its budget")
}

// operatorOnly returns an error if an agent makes the call.
func (d *Daemon) operatorOnly(ctx context.Context) error {
	caller, err := d.caller(ctx)
	if err == nil && caller != nil {
		err = status.Error(codes.PermissionDenied, "only the operator can rename an agent, change or reset a budget, or change a context window or instructions")
	}
	return err
}

func checkBudget(usd float64) error {
	if !(usd > 0) || math.IsInf(usd, 0) {
		return status.Error(codes.InvalidArgument, "a budget must be more than $0")
	}
	return nil
}

// unloadStale closes a process that has outdated instructions or limits, unless
// it is in the middle of something. The next message starts one with the current
// ones.
func (d *Daemon) unloadStale(p *process, agent *pb.Agent) {
	if p.stale && d.live[agent.Id] == p && agent.State == pb.AgentState_AGENT_STATE_IDLE && agent.Compaction == nil {
		delete(d.live, agent.Id)
		d.unload(p)
	}
}
