// Package registry reads the repos a registry file names: which exist, who owns each,
// where each is checked out, and which provider hosts it.
package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/datapointchris/prs/internal/rootedpath"
)

// The names of the providers prs reads. A file names its default, and an entry can override
// it. Which names a registry may use is the caller's to say, from the providers it reads.
const (
	GitHub    = "github"
	Bitbucket = "bitbucket"
)

// Repo is one active registry entry.
type Repo struct {
	Name string
	// Owner is the GitHub owner, or the Bitbucket project key.
	Owner string
	// Slug is owner/name, which identifies the repo on its provider. Two Bitbucket projects
	// can each hold a repo of one name.
	Slug     string
	Path     string
	Provider string
}

// document is the registry as written. status and owner are required rather than
// defaulted, because a reader that defaults a field it filters on drops a repo silently,
// and every list it prints still looks plausible.
type document struct {
	Provider string `json:"provider"`
	Repos    []struct {
		Name     string  `json:"name"`
		Owner    *string `json:"owner"`
		Path     string  `json:"path"`
		Status   *string `json:"status"`
		Provider string  `json:"provider"`
	} `json:"repos"`
}

// showsExample points a refusal of a registry's shape at the help that shows one.
const showsExample = "as prs config path --help shows"

// Load reads every active repo the file names, in the file's order. It refuses a repo on a
// provider outside known, and a path rootedpath.Expand refuses.
func Load(path string, known []string) ([]Repo, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the registry: %w", err)
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("the registry %s should be a JSON object holding a repos array, %s: %w", path, showsExample, err)
	}
	fallback := doc.Provider
	if fallback == "" {
		fallback = GitHub
	}
	var repos []Repo
	for _, entry := range doc.Repos {
		if entry.Status == nil {
			return nil, fmt.Errorf("the registry %s gives %q no status, and prs reads only the repos whose status is active, %s", path, entry.Name, showsExample)
		}
		if *entry.Status != "active" {
			continue
		}
		if entry.Owner == nil {
			return nil, fmt.Errorf("the registry %s gives %q no owner, which is its GitHub owner or Bitbucket project key, %s", path, entry.Name, showsExample)
		}
		provider := entry.Provider
		if provider == "" {
			provider = fallback
		}
		if !slices.Contains(known, provider) {
			return nil, fmt.Errorf("the registry %s puts %q on %q, and prs reads %s",
				path, entry.Name, provider, strings.Join(known, " and "))
		}
		// An entry naming no path is a repo not checked out here.
		var checkout string
		if entry.Path != "" {
			if checkout, err = rootedpath.Expand(entry.Path); err != nil {
				return nil, fmt.Errorf("the registry %s gives %q a path prs cannot read: %w", path, entry.Name, err)
			}
		}
		repos = append(repos, Repo{
			Name: entry.Name, Owner: *entry.Owner, Slug: *entry.Owner + "/" + entry.Name,
			Path: checkout, Provider: provider,
		})
	}
	return repos, nil
}

// Hosted is the repos one provider hosts.
func Hosted(repos []Repo, provider string) []Repo {
	var hosted []Repo
	for _, repo := range repos {
		if repo.Provider == provider {
			hosted = append(hosted, repo)
		}
	}
	return hosted
}
