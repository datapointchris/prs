package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/datapointchris/gotermstyle"
	"github.com/spf13/cobra"

	"github.com/datapointchris/prs/internal/board"
	"github.com/datapointchris/prs/internal/config"
)

// configShownVersion is the schema_version prs config show --json prints. It moves when a
// field goes or changes meaning, and stays when one is added.
const configShownVersion = 1

// configShown is what prs config show prints, as text or as JSON: each setting, the layer it
// came from, and whether this machine offers what the config adds. cmd/prs/config.schema.json
// is its shape.
type configShown struct {
	SchemaVersion             int               `json:"schema_version"`
	ConfigFile                pathShown         `json:"config_file"`
	IgnoredKeys               []string          `json:"ignored_keys"`
	Repos                     reposShown        `json:"repos"`
	RefreshEverySeconds       settingShown      `json:"refresh_every_seconds"`
	ClosedRefreshEverySeconds settingShown      `json:"closed_refresh_every_seconds"`
	DiffSectionMaxLines       settingShown      `json:"diff_section_max_lines"`
	ListingCache              pathShown         `json:"listing_cache"`
	WindowActions             []windowShown     `json:"window_actions"`
	Tabs                      []tabShown        `json:"tabs"`
	Recaps                    *recapsShown      `json:"recaps"`
	WorktreeRoot              worktreeRootShown `json:"worktree_root"`
	MergeFixes                []fixShown        `json:"merge_fixes"`
}

type pathShown struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
}

// reposShown is where the repos prs reads come from. Registry is nil where owners names them,
// and the default path where nothing is there and the viewer's own repos are read.
type reposShown struct {
	Registry *pathShown `json:"registry"`
	Owners   []string   `json:"owners"`
	From     string     `json:"from"`
}

type settingShown struct {
	Value int    `json:"value"`
	From  string `json:"from"`
}

type worktreeRootShown struct {
	Value string `json:"value"`
	From  string `json:"from"`
}

// offerShown is whether prs offers a key the config adds. Refused says why prs will not bind
// it on any machine, and Missing which programs this machine's PATH lacks.
type offerShown struct {
	Offered bool     `json:"offered"`
	Refused *string  `json:"refused"`
	Missing []string `json:"missing"`
}

func offerOf(refused error, missing []string) offerShown {
	offer := offerShown{Offered: refused == nil && len(missing) == 0, Missing: append([]string{}, missing...)}
	if refused != nil {
		why := refused.Error()
		offer.Refused = &why
	}
	return offer
}

func (o offerShown) words(pal gotermstyle.Palette) string {
	switch {
	case o.Refused != nil:
		return pal.Paint(gotermstyle.CodeRed, "refused, "+*o.Refused)
	case !o.Offered:
		return pal.Paint(gotermstyle.CodeYellow, "not offered, missing "+strings.Join(o.Missing, ", "))
	}
	return pal.Paint(gotermstyle.CodeGreen, "offered")
}

type windowShown struct {
	Key             string `json:"key"`
	Label           string `json:"label"`
	RunsReviewRound bool   `json:"runs_review_round"`
	offerShown
}

type fixShown struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Blockers []string `json:"blockers"`
	offerShown
}

// tabShown is a tab a config can leave out, and why this one does.
type tabShown struct {
	Name   string  `json:"name"`
	Drawn  bool    `json:"drawn"`
	Absent *string `json:"absent"`
}

type recapsShown struct {
	List  []string `json:"list"`
	Show  []string `json:"show"`
	Write []string `json:"write"`
}

func pathNow(path string) pathShown {
	_, err := os.Stat(path)
	return pathShown{Path: path, Exists: err == nil}
}

func configShownOf(cfg config.Config) (configShown, error) {
	shown := configShown{
		SchemaVersion:             configShownVersion,
		ConfigFile:                pathShown{Path: cfg.File, Exists: cfg.Exists},
		IgnoredKeys:               append([]string{}, cfg.UnknownKeys...),
		Repos:                     reposShown{Owners: append([]string{}, cfg.Owners...), From: cfg.ReposFrom},
		RefreshEverySeconds:       settingShown{int(cfg.RefreshEvery.Seconds()), cfg.RefreshFrom},
		ClosedRefreshEverySeconds: settingShown{int(cfg.ClosedRefreshEvery.Seconds()), cfg.ClosedRefreshFrom},
		DiffSectionMaxLines:       settingShown{cfg.DiffSectionMaxLines, cfg.DiffSectionFrom},
		WindowActions:             []windowShown{},
		Tabs:                      []tabShown{},
		WorktreeRoot:              worktreeRootShown{cfg.WorktreeRoot, cfg.WorktreeRootFrom},
		MergeFixes:                []fixShown{},
	}
	if cfg.ReposFrom != config.FromOwners {
		path := cfg.Registry
		if cfg.ReposFrom == config.FromViewer {
			var err error
			if path, err = config.DefaultRegistry(); err != nil {
				return shown, err
			}
		}
		registry := pathNow(path)
		shown.Repos.Registry = &registry
	}
	listings, err := config.ListingCacheDir()
	if err != nil {
		return shown, err
	}
	shown.ListingCache = pathNow(listings)
	for _, action := range cfg.WindowActions {
		shown.WindowActions = append(shown.WindowActions, windowShown{
			Key: action.Key, Label: action.Label, RunsReviewRound: action.RunsReviewRound,
			offerShown: offerOf(board.Refused(action), action.Missing()),
		})
	}
	for _, tab := range tuiTabs {
		if tab.absent == nil {
			continue
		}
		row := tabShown{Name: tab.name, Drawn: true}
		if why := tab.absent(cfg); why != "" {
			row.Drawn, row.Absent = false, &why
		}
		shown.Tabs = append(shown.Tabs, row)
	}
	if recaps := cfg.Recaps; recaps.Named() {
		shown.Recaps = &recapsShown{List: recaps.List, Show: recaps.Show, Write: append([]string{}, recaps.Write...)}
	}
	for _, fix := range cfg.MergeFixes {
		shown.MergeFixes = append(shown.MergeFixes, fixShown{
			Key: fix.Key, Label: fix.Label, Blockers: fix.Blockers,
			offerShown: offerOf(board.RefusedFix(fix), fix.Missing()),
		})
	}
	return shown, nil
}

func (s configShown) print(out io.Writer) {
	pal := gotermstyle.PaletteFor(out)
	line := func(name, format string, values ...any) {
		_, _ = fmt.Fprintf(out, "%s  %s\n", pal.Bold(fmt.Sprintf("%-8s", name)), fmt.Sprintf(format, values...))
	}
	orNotThere := func(p pathShown, code, words string) string {
		if p.Exists {
			return p.Path
		}
		return p.Path + pal.Paint(code, "  "+words)
	}
	line("config", "%s", orNotThere(s.ConfigFile, gotermstyle.CodeYellow, "not there"))
	for _, key := range s.IgnoredKeys {
		line("ignored", "%s  %s", key, pal.Paint(gotermstyle.CodeYellow, "prs "+buildVersion()+" does not read it"))
	}
	switch s.Repos.From {
	case config.FromOwners:
		line("owners", "%s  from %s", strings.Join(s.Repos.Owners, ", "), s.Repos.From)
	case config.FromViewer:
		line("repos", "your own on GitHub, because no registry is at %s and the config names no owners", s.Repos.Registry.Path)
	default:
		line("registry", "%s  from %s", orNotThere(*s.Repos.Registry, gotermstyle.CodeRed, "not there"), s.Repos.From)
	}
	line("refresh", "open every %d seconds  from %s", s.RefreshEverySeconds.Value, s.RefreshEverySeconds.From)
	line("", "closed and the summary's history every %d seconds  from %s", s.ClosedRefreshEverySeconds.Value, s.ClosedRefreshEverySeconds.From)
	line("diff", "shown whole up to %d changed lines  from %s", s.DiffSectionMaxLines.Value, s.DiffSectionMaxLines.From)
	line("cache", "%s", orNotThere(s.ListingCache, gotermstyle.CodeYellow, "not there until prs tui reads"))
	for _, action := range s.WindowActions {
		state := action.words(pal)
		if action.RunsReviewRound {
			state += ", runs review rounds"
		}
		line("key "+action.Key, "%s  %s", action.Label, state)
	}
	for _, tab := range s.Tabs {
		state := pal.Paint(gotermstyle.CodeGreen, "drawn")
		if !tab.Drawn {
			state = pal.Paint(gotermstyle.CodeYellow, "not drawn, because "+*tab.Absent)
		}
		line("tab", "%s  %s", tab.Name, state)
	}
	if s.Recaps != nil {
		_, _ = fmt.Fprintf(out, "%s\n", pal.Bold("recaps  "))
		for _, command := range []struct {
			name string
			argv []string
		}{{"list", s.Recaps.List}, {"show", s.Recaps.Show}, {"write", s.Recaps.Write}} {
			if len(command.argv) > 0 {
				line("  "+command.name, "%s", shellWords(command.argv))
			}
		}
	}
	line("worktree", "%s  from %s", s.WorktreeRoot.Value, s.WorktreeRoot.From)
	for _, fix := range s.MergeFixes {
		line("fix "+fix.Key, "%s  for %s  %s", fix.Label, strings.Join(fix.Blockers, ", "), fix.words(pal))
	}
}

func configShowCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print each setting, the value it resolved to, and where that came from",
		Long: `Print each setting, the value it resolved to, and where that came from: the environment,
the config file or prs's default. Each window action, tab and merge fix the config adds
says whether this machine offers it, and why not where it does not.

--json prints the same as one object. cmd/prs/config.schema.json in prs's repository is
that shape.`,
		Example: `  # each setting prs resolved, such as the registry and refresh interval, and its source
  prs config show
  # the same, read against another registry for one run
  PRS_REPOS_REGISTRY=./repos.json prs config show
  # each window action this machine does not offer, and why
  prs config show --json | jq '.window_actions[] | select(.offered | not) | {key, refused, missing}'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			shown, err := configShownOf(cfg)
			if err != nil {
				return err
			}
			if asJSON {
				encoder := json.NewEncoder(cmd.OutOrStdout())
				encoder.SetIndent("", "  ")
				encoder.SetEscapeHTML(false)
				return encoder.Encode(shown)
			}
			shown.print(cmd.OutOrStdout())
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the settings as one JSON object, in the shape cmd/prs/config.schema.json gives")
	return cmd
}
