package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"projectforge/modules/agentlens/server"
)

const profileUsage = `Usage: agentlens profile [NAME] [flags]

Shows a profile, or changes the fields given as flags. NAME is a tag or name of a
person or an agent. Without it, the profile is your own. AgentLens must be running.

Every agent can read all profiles, so keep private facts out of them.

`

// profile runs "agentlens profile".
func profile(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("profile", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() { fmt.Fprint(out, profileUsage); flags.PrintDefaults() }
	base := flags.String("url", "http://127.0.0.1:7717", "where AgentLens runs")
	flags.String("tag", "", "what agents address you with, after @; empty goes back to the -user of the server")
	flags.String("name", "", "full name")
	flags.String("call", "", "what to call you, separated by commas")
	flags.String("description", "", "what others should know")
	flags.String("personality", "", "how an agent should come across")
	flags.String("born", "", "date of birth, as in 1990-04-05; an agent has the day it was created by default")
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected %q; put the name first, in quotes", flags.Arg(0))
	}
	change := map[string]any{}
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "url":
		case "call":
			change["callNames"] = strings.Split(f.Value.String(), ",")
		case "born":
			change["birthDate"] = f.Value.String()
		default:
			change[f.Name] = f.Value.String()
		}
	})
	if len(change) > 0 && os.Getenv("AGENTD_AGENT_ID") != "" {
		return errors.New("only the operator can change profiles")
	}

	if name == "" {
		name = "me"
	}
	var found []server.Profile
	if err := call("GET", *base+"/api/profiles?name="+url.QueryEscape(name), nil, &found); err != nil {
		return err
	}
	if len(change) > 0 {
		if len(found) != 1 {
			return fmt.Errorf("%d profiles have the name %q; use a tag", len(found), name)
		}
		body, err := json.Marshal(change)
		if err != nil {
			return err
		}
		if err := call("PATCH", *base+"/api/profiles/"+url.PathEscape(found[0].ID), body, &found[0]); err != nil {
			return err
		}
	}
	for _, p := range found {
		for _, line := range [][2]string{
			{"Tag", p.Tag}, {"Name", p.Name}, {"Call them", strings.Join(p.CallNames, ", ")}, {"Kind", p.Kind},
			{"Description", p.Description}, {"Personality", p.Personality}, {"Born", p.BirthDate}, {"Picture", p.Picture},
		} {
			if line[1] != "" {
				fmt.Fprintf(out, "%-12s %s\n", line[0]+":", line[1])
			}
		}
	}
	return nil
}

func call(method, target string, body []byte, result any) error {
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(server.CommandHeader, "profile")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("AgentLens does not answer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var refusal struct{ Error string }
		if json.NewDecoder(resp.Body).Decode(&refusal) != nil || refusal.Error == "" {
			refusal.Error = "AgentLens answered " + resp.Status
		}
		return errors.New(refusal.Error)
	}
	return json.NewDecoder(resp.Body).Decode(result)
}
