package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

// Profiles describe people and agents to each other. They are kept here, because
// agentd only runs agents. It gets what agents must know as plain text.

// Profile is one as everyone sees it.
type Profile struct {
	ID          string   `json:"id"`   // agentd's ID of an agent, or "me" for the user.
	Kind        string   `json:"kind"` // person or agent
	Tag         string   `json:"tag"`  // Without "@".
	Name        string   `json:"name"` // In full.
	CallNames   []string `json:"callNames"`
	Description string   `json:"description"`
	Personality string   `json:"personality"`
	BirthDate   string   `json:"birthDate"` // As in 1990-04-05, or empty. By default the day an agent was created.
	Picture     string   `json:"picture"`   // URL
}

const (
	myProfile = "me"

	maxName      = 100
	maxCallNames = 5
	maxAbout     = 10_000

	// CommandHeader marks requests from the agentlens command.
	CommandHeader = "X-Agentlens-Command"
)

// person is the user's profile, with the tag that is in use.
func (s *Server) person(ctx context.Context) (store.Profile, error) {
	p, err := s.store.Profile(ctx, "")
	if err != nil {
		return store.Profile{Tag: s.user}, err
	}
	if p.Tag == "" {
		p.Tag = s.user
	}
	return *p, nil
}

// adopt returns an agent with its profile, and makes one if it has none. ok is false if
// the database failed. s.mu must be held.
func (s *Server) adopt(a *pb.Agent) (agent Agent, ok bool) {
	agent = toAgent(a)
	p, err := s.ensureProfile(s.shutdown, a.Id)
	if err == nil && p.PictureID == "" {
		var face store.Picture
		if face, err = s.newFace(s.shutdown, a.ParentId == ""); err == nil {
			err = s.store.SetPicture(s.shutdown, a.Id, face)
			p.PictureID = face.ID
		}
	}
	if err != nil {
		if s.shutdown.Err() == nil {
			slog.Error("read or make a profile", "agent", a.Id, "error", err)
		}
		return agent, false
	}
	agent.Personality, agent.Picture = p.Personality, pictureURL(a.Id, p.PictureID)
	return agent, true
}

// ensureProfile returns an agent's profile, after making one if necessary.
func (s *Server) ensureProfile(ctx context.Context, agentID string) (*store.Profile, error) {
	p, err := s.store.Profile(ctx, agentID)
	if err == nil && p == nil {
		p = &store.Profile{AgentID: agentID}
		err = s.store.PutProfile(ctx, p)
	}
	return p, err
}

// outdate has instructions sent to agentd: an agent's, or the shared ones for "".
// s.mu must be held.
func (s *Server) outdate(agentID string) {
	s.outdated[agentID] = true
	select {
	case s.instruct <- struct{}{}:
	default:
	}
}

// sendInstructions keeps agentd's copy of our instructions up to date. agentd stores
// them, so agents also have them while AgentLens is down.
func (s *Server) sendInstructions(ctx context.Context) error {
	for {
		// Under the same lock as changes, or one made in between would not be sent.
		s.mu.Lock()
		person, err := s.person(ctx)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		outdated, texts := s.outdated, map[string]string{}
		s.outdated = map[string]bool{}
		for _, a := range s.known {
			if outdated[a.ID] && !a.Deleted {
				texts[a.ID] = instructions(a)
			}
		}
		s.mu.Unlock()
		if outdated[""] {
			_, err := s.agents.SetSharedInstructions(ctx, &pb.SetSharedInstructionsRequest{Text: s.sharedInstructions(person)})
			if err := refused("", err); err != nil {
				return err
			}
		}
		for id, text := range texts {
			_, err := s.agents.UpdateAgent(ctx, &pb.UpdateAgentRequest{AgentId: id, ExtraInstructions: &text})
			if err := refused(id, err); err != nil {
				return err
			}
		}
		select {
		case <-s.instruct:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// refused logs an error that would come again. Others are returned: after
// reconnecting, everything is compared again.
func refused(agentID string, err error) error {
	switch status.Code(err) {
	case codes.Unimplemented, codes.InvalidArgument, codes.NotFound, codes.FailedPrecondition, codes.PermissionDenied:
		slog.Warn("agentd did not take instructions", "agent", agentID, "error", status.Convert(err).Message())
		return nil
	}
	return err
}

// instructions are the ones for one agent.
func instructions(a Agent) string {
	if a.Personality == "" {
		return ""
	}
	return "The operator gave you this personality. Let it show in what you write to others, but not at the cost of your work:\n" + a.Personality
}

// sharedInstructions tell all agents about their user and this app.
func (s *Server) sharedInstructions(p store.Profile) string {
	who := "the human you work for"
	switch {
	case p.Name != "" && p.Tag != "":
		who = fmt.Sprintf("%s (@%s), %s", p.Name, p.Tag, who)
	case p.Name != "":
		who = p.Name + ", " + who
	case p.Tag != "":
		who = "@" + p.Tag + ", " + who
	}
	call := ""
	if len(p.CallNames) > 0 {
		call = " When you use their name, call them " + strings.Join(p.CallNames, " or ") + "."
	}
	return fmt.Sprintf(`Messages with from_type="operator" come from %s. "The operator" always means them.%s

Names and profiles are there so that you know who someone is. Do not address people or agents by name in every message, only where it is needed, for example to make clear who is meant.

They read your messages in AgentLens, a chat app. It shows images, so attach a screenshot rather than giving its path. It also shows HTML files, for example a system diagram: attach one .html file with inline CSS and SVG. Scripts and remote files do not work in it.

People and agents have profiles in AgentLens. To find out who a tag or name belongs to, run: curl -sS --get "%[3]s/api/profiles" --data-urlencode "name=TAG OR NAME". It gives their tag, full name, what to call them, description, personality, picture and whether they are a person or an agent. Without name you get everyone's. Only the operator changes profiles.

Your chat with the operator and each channel have their own to-do list, for ideas to handle later. Whenever the operator says, in whatever words, that something should be done but not now ("let's do it later", "not now", "add it to the list"), add it to the list of the chat they said it in, with a short, clear title, do not start on it, and say in your reply that you added it. Skip it only if that same list already has it. In a channel the tagged agent does this. If nobody is tagged, the agent whose work it fits best does. If that is not clearly you, run sleep 20, look at the list, and add it only if it is still missing; if it is there, stay silent. When it is clear in the chat that a to-do is done, mark it done.
- See the list: curl -sS "%[3]s/api/checklists/CHAT?agent=$AGENTD_AGENT_ID". For a message without a context, CHAT is $AGENTD_AGENT_ID. For one with a context, it is the channel's name without #.
- Add one: the same with --data-urlencode "title=TITLE".
- Mark one done: curl -sS -X PUT "%[3]s/api/checklists/CHAT/TODO_ID?agent=$AGENTD_AGENT_ID".

Your profile picture is what others see next to your messages, and the one part of your profile that you may change. Do it when asked, or when another suits you better.
- A built-in face, named EYES-MOUTH (eyes: %[4]s; mouths: %[5]s): curl -sS -X PUT "%[3]s/api/agents/$AGENTD_AGENT_ID/picture?agent=$AGENTD_AGENT_ID&face=shades-grin"
- An image of your own (PNG, JPEG, GIF or WebP, up to 2 MB, best square): curl -sS -T PATH "%[3]s/api/agents/$AGENTD_AGENT_ID/picture?agent=$AGENTD_AGENT_ID"`,
		who, call, s.URL, faceEyes, faceMouths)
}

// callName is what to call the user in a sentence.
func callName(p store.Profile) string {
	name := p.Name
	if len(p.CallNames) > 0 {
		name = p.CallNames[0]
	}
	return mention(name)
}

// mention is a name as it goes into a message, where "@" would address someone.
func mention(name string) string {
	if name = strings.ReplaceAll(name, "@", ""); name == "" {
		return "the operator"
	}
	return name
}

// fromOperator refuses requests that come from neither a browser nor the agentlens
// command, which agents cannot use. There is no login, so this keeps agents from
// changing profiles by mistake, not from pretending to be a browser.
func fromOperator(w http.ResponseWriter, r *http.Request) bool {
	if byOperator(r) {
		return true
	}
	respondError(w, http.StatusForbidden, "only the operator can change this, in the web app or with the agentlens profile command")
	return false
}

func byOperator(r *http.Request) bool { return fromBrowser(r) || r.Header.Get(CommandHeader) != "" }

func fromBrowser(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Origin") != ""
}

// findProfiles answers who a tag or name belongs to. Several can have the same.
func (s *Server) findProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.profiles(r.Context())
	if err != nil {
		respondProfileError(w, err)
		return
	}
	if name := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("name")), "@"); name != "" {
		profiles = slices.DeleteFunc(profiles, func(p Profile) bool {
			return !slices.ContainsFunc(append(p.CallNames, p.ID, p.Tag, p.Name), func(have string) bool { return strings.EqualFold(have, name) })
		})
		if len(profiles) == 0 {
			respondError(w, http.StatusNotFound, fmt.Sprintf("nobody has the tag or name %q; without a name you get all profiles", name))
			return
		}
	}
	respond(w, http.StatusOK, profiles)
}

// profiles returns the user's and those of all agents that are not deleted.
func (s *Server) profiles(ctx context.Context) ([]Profile, error) {
	person, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	stored, err := s.store.Profiles(ctx)
	if err != nil {
		return nil, err
	}
	me := Profile{ID: myProfile, Kind: "person", Tag: person.Tag, Name: person.Name, CallNames: person.CallNames, Description: person.Description, Personality: person.Personality, BirthDate: person.BirthDate}
	if person.PictureID != "" {
		me.Picture = s.URL + "/api/me/picture"
	}
	all := []Profile{me}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.known {
		if a.Deleted {
			continue
		}
		p := Profile{ID: a.ID, Kind: "agent", Tag: a.Name, Name: a.Name, CallNames: []string{}, Description: a.Description, Personality: a.Personality}
		p.BirthDate = birthday(a.created, time.Local)
		if a.Picture != "" {
			p.Picture = s.URL + a.Picture
		}
		if own := stored[a.ID]; own != nil {
			if own.Name != "" {
				p.Name = own.Name
			}
			if own.Description != "" {
				p.Description = own.Description
			}
			if own.CallNames != nil {
				p.CallNames = own.CallNames
			}
			if own.BirthDate != "" {
				p.BirthDate = own.BirthDate
			}
		}
		all = append(all, p)
	}
	return all, nil
}

// birthday is the day on which an agent was created, or empty if that is unknown.
func birthday(created time.Time, zone *time.Location) string {
	if created.IsZero() {
		return ""
	}
	return created.In(zone).Format(time.DateOnly)
}

// profileChange has the fields to replace. Empty ones go back to the default.
type profileChange struct {
	Tag         *string   `json:"tag"`
	Name        *string   `json:"name"`
	CallNames   *[]string `json:"callNames"`
	Description *string   `json:"description"`
	Personality *string   `json:"personality"`
	BirthDate   *string   `json:"birthDate"`
}

// check tidies the fields and returns what is wrong with them.
func (c *profileChange) check() error {
	if c.Tag != nil {
		*c.Tag = strings.TrimPrefix(strings.TrimSpace(*c.Tag), "@")
		if strings.ContainsAny(*c.Tag, "@\"") || len(strings.Fields(*c.Tag)) > 1 {
			return errors.New("a tag is one word without @ or quotes")
		}
	}
	if c.BirthDate != nil && *c.BirthDate != "" {
		// Somewhere it may be tomorrow already.
		born, err := time.Parse(time.DateOnly, *c.BirthDate)
		if err != nil || born.Year() < 1 || born.After(time.Now().Add(24*time.Hour)) {
			return errors.New("a date of birth is a past date like 1990-04-05")
		}
	}
	names := []*string{}
	for _, name := range []*string{c.Tag, c.Name} {
		if name != nil {
			names = append(names, name)
		}
	}
	if c.CallNames != nil {
		for i := range *c.CallNames {
			names = append(names, &(*c.CallNames)[i])
		}
	}
	for _, name := range names {
		*name = strings.Join(strings.Fields(*name), " ")
		if utf8.RuneCountInString(*name) > maxName {
			return fmt.Errorf("a name can have at most %d characters", maxName)
		}
	}
	if c.CallNames != nil {
		*c.CallNames = slices.DeleteFunc(append([]string{}, *c.CallNames...), func(name string) bool { return name == "" })
		if len(*c.CallNames) > maxCallNames {
			return fmt.Errorf("at most %d names to call someone", maxCallNames)
		}
	}
	for what, text := range map[string]*string{"description": c.Description, "personality": c.Personality} {
		if text == nil {
			continue
		}
		if *text = strings.TrimSpace(*text); utf8.RuneCountInString(*text) > maxAbout {
			return fmt.Errorf("a %s can have at most %d characters", what, maxAbout)
		}
	}
	return nil
}

func (s *Server) patchProfile(w http.ResponseWriter, r *http.Request) {
	if !fromOperator(w, r) {
		return
	}
	id := r.PathValue("id")
	agentID := id
	if id == myProfile {
		agentID = ""
	} else if !s.isKnown(id) {
		respondError(w, http.StatusNotFound, "unknown profile")
		return
	}
	var change profileChange
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxProfileJSON)).Decode(&change); err != nil || change == (profileChange{}) {
		respondError(w, http.StatusBadRequest, "send JSON with a tag, name, callNames, description, personality or birthDate")
		return
	}
	if err := change.check(); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if change.Tag != nil && agentID != "" {
		respondError(w, http.StatusBadRequest, "an agent's tag is its name in agentd; rename the agent instead")
		return
	}
	taken, err := s.changeProfile(r.Context(), agentID, change)
	if taken {
		respondError(w, http.StatusConflict, "an agent has this name already")
		return
	}
	if err != nil {
		respondProfileError(w, err)
		return
	}
	profiles, err := s.profiles(r.Context())
	if err != nil {
		respondProfileError(w, err)
		return
	}
	for _, p := range profiles {
		if p.ID == id {
			respond(w, http.StatusOK, p)
			return
		}
	}
	respondError(w, http.StatusNotFound, "unknown profile") // Deleted just now.
}

func respondProfileError(w http.ResponseWriter, err error) {
	slog.Error("profiles", "error", err)
	respondError(w, http.StatusInternalServerError, "could not read or store the profile")
}

// changeProfile stores a checked change and tells browsers and agentd. taken means
// that the user's new tag is an agent's name.
func (s *Server) changeProfile(ctx context.Context, agentID string, c profileChange) (taken bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Tag != nil && slices.ContainsFunc(s.known, func(a Agent) bool { return !a.Deleted && strings.EqualFold(a.Name, *c.Tag) }) {
		return true, nil
	}
	p, err := s.ensureProfile(ctx, agentID)
	if err != nil {
		return false, err
	}
	for to, from := range map[*string]*string{&p.Tag: c.Tag, &p.Name: c.Name, &p.Description: c.Description, &p.Personality: c.Personality, &p.BirthDate: c.BirthDate} {
		if from != nil {
			*to = *from
		}
	}
	if c.CallNames != nil {
		p.CallNames = *c.CallNames
	}
	if err := s.store.PutProfile(ctx, p); err != nil {
		return false, err
	}
	s.outdate(agentID)
	if agentID == "" {
		me, err := s.me(ctx)
		if err == nil {
			s.publish(update{Type: "me", Me: me})
		}
		return false, err
	}
	for i := range s.known {
		if s.known[i].ID == agentID {
			s.known[i].Personality = p.Personality
		}
	}
	s.publish(update{Type: "agents", Agents: s.known})
	return false, nil
}
