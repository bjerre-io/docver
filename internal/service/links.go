package service

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"

	"go.yaml.in/yaml/v3"
)

// A set's link to its code, from docver.yaml at the top of the set
// (changes/project-onboarding.md, The link: files on both ends):
//
//	repo: ssh://git@10.42.0.1:2222/bjerre/sxsw.git   (or a list, for a set several repos share)
//	beads:
//	  database: sxsw
//	  prefix: sx
//
// beads may also be a list of such entries. Read at reindex; a file docver can't
// parse leaves the set without links and is logged, it never fails the reindex.

// ConfigFile is the set's settings file, beside its documents.
const ConfigFile = "docver.yaml"

type BeadsLink struct {
	Database string `yaml:"database" json:"database"`
	Prefix   string `yaml:"prefix" json:"prefix,omitempty"`
}

type SetLinks struct {
	Repos []string    `json:"repos,omitempty"`
	Beads []BeadsLink `json:"beads,omitempty"`
}

var (
	databaseName = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	beadsPrefix  = regexp.MustCompile(`^[a-z][a-z0-9]{0,9}$`)
)

// parseSetLinks reads repo and beads from docver.yaml's content.
func parseSetLinks(content string) (SetLinks, error) {
	var raw struct {
		Repo  yaml.Node `yaml:"repo"`
		Beads yaml.Node `yaml:"beads"`
	}
	if err := yaml.Unmarshal([]byte(content), &raw); err != nil {
		return SetLinks{}, err
	}
	var l SetLinks
	switch raw.Repo.Kind {
	case 0:
	case yaml.ScalarNode:
		if raw.Repo.Value != "" {
			l.Repos = []string{raw.Repo.Value}
		}
	case yaml.SequenceNode:
		if err := raw.Repo.Decode(&l.Repos); err != nil {
			return SetLinks{}, fmt.Errorf("repo: %w", err)
		}
	default:
		return SetLinks{}, fmt.Errorf("repo: a URL or a list of them")
	}
	var list []BeadsLink
	switch raw.Beads.Kind {
	case 0:
	case yaml.MappingNode:
		var one BeadsLink
		if err := raw.Beads.Decode(&one); err != nil {
			return SetLinks{}, fmt.Errorf("beads: %w", err)
		}
		list = []BeadsLink{one}
	case yaml.SequenceNode:
		if err := raw.Beads.Decode(&list); err != nil {
			return SetLinks{}, fmt.Errorf("beads: %w", err)
		}
	default:
		return SetLinks{}, fmt.Errorf("beads: a mapping (database, prefix) or a list of them")
	}
	seen := map[string]bool{}
	for _, b := range list {
		if !databaseName.MatchString(b.Database) {
			return SetLinks{}, fmt.Errorf("beads database %q: letters, digits and _ only", b.Database)
		}
		if b.Prefix != "" && !beadsPrefix.MatchString(b.Prefix) {
			return SetLinks{}, fmt.Errorf("beads prefix %q: a lowercase letter, then letters and digits (at most 10)", b.Prefix)
		}
		if !seen[b.Database] {
			seen[b.Database] = true
			l.Beads = append(l.Beads, b)
		}
	}
	return l, nil
}

func (l SetLinks) repos() []string {
	if l.Repos == nil {
		return []string{}
	}
	return l.Repos
}

func (l SetLinks) beadsJSON() []byte {
	if l.Beads == nil {
		return []byte("[]")
	}
	b, _ := json.Marshal(l.Beads)
	return b
}

// setLinks reads docver.yaml at the commit, if the set has one.
func (s *Service) setLinks(ctx context.Context, slug, commit string, tree map[string]string) SetLinks {
	if tree[ConfigFile] == "" {
		return SetLinks{}
	}
	f, err := s.FJ.File(ctx, s.Cfg.Org, slug, ConfigFile, commit)
	if err != nil {
		s.Log.Warn("docver.yaml", "set", slug, "err", err)
		return SetLinks{}
	}
	l, err := parseSetLinks(f.Content)
	if err != nil {
		s.Log.Warn("docver.yaml", "set", slug, "err", err)
		return SetLinks{}
	}
	return l
}

// beadDatabases is what the poller reads: the databases configured for docver
// (BEADS_DATABASES) and those a set's docver.yaml names, if the server has them.
func (s *Service) beadDatabases(ctx context.Context) []string {
	want := map[string]bool{}
	for _, d := range s.Beads.Databases() {
		want[d] = true
	}
	rows, err := s.DB.Query(ctx, `select distinct b->>'database' from doc_set, jsonb_array_elements(beads) b`)
	if err != nil {
		s.Log.Warn("beads databases", "err", err)
	} else {
		var named []string
		for rows.Next() {
			var d string
			if rows.Scan(&d) == nil && !want[d] {
				named = append(named, d)
			}
		}
		rows.Close()
		if len(named) > 0 {
			have, err := s.Beads.Existing(ctx)
			if err != nil {
				s.Log.Warn("beads databases", "err", err)
			}
			for _, d := range named {
				if have[d] {
					want[d] = true
				} else if err == nil && !s.missingLogged[d] {
					s.missingLogged[d] = true
					s.Log.Warn("beads database named in a docver.yaml doesn't exist", "database", d)
				}
			}
		}
	}
	out := make([]string, 0, len(want))
	for d := range want {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// BeadDatabases is what the beads poller reads now (nil without beads).
func (s *Service) BeadDatabases(ctx context.Context) []string {
	if s.Beads == nil {
		return nil
	}
	return s.beadDatabases(ctx)
}
