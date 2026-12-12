package artwork

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/fabiogoma/retroarch/internal/library"
)

const (
	// CheatLives and CheatContinues are the descriptions written into generated .cht files.
	CheatLives     = "Infinite Lives"
	CheatContinues = "Infinite Continues"

	// EmptyCheatFile marks a game with a matched upstream file but no usable lives/continues code.
	EmptyCheatFile = "cheats = 0\n"

	maxCheatCodes = 40
)

var (
	cheatLineRe = regexp.MustCompile(`^cheat(\d+)_(\w+)\s*=\s*"?(.*?)"?\s*$`)

	livesRe     = regexp.MustCompile(`(?i)\b(lives|lifes?)\b`)
	continuesRe = regexp.MustCompile(`(?i)\b(continues?|credits?|retr(?:y|ies))\b`)
	maxedRe     = regexp.MustCompile(`(?i)(infinite|unlimited|\binf\b|\bmax(?:imum)?\b|\b99\b|\balways\b|never (?:lose|decrease)|(?:don'?t|do not|doesn'?t) (?:lose|decrease|decrement)|freeze)`)
	notLivesRe  = regexp.MustCompile(`(?i)(\bbar\b|meter|gauge|energy|health|\bhp\b|timer|\btime\b|boss|enem|score|\bitem|jump|unlock|select|menu|code)`)
	notContRe   = regexp.MustCompile(`(?i)(\bbar\b|meter|score|money|coin|cash|gold|shop|select|menu|display|hide)`)
)

type cheat struct {
	desc, code string
	simple     bool
}

// parseCheats reads a libretro .cht file. Cheats with extra fields such as handler/address
// cannot be joined with "+", so they are flagged as not simple.
func parseCheats(data []byte) []cheat {
	byIndex := map[int]*cheat{}
	var order []int
	for _, line := range strings.Split(string(data), "\n") {
		m := cheatLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		var idx int
		fmt.Sscanf(m[1], "%d", &idx)
		c := byIndex[idx]
		if c == nil {
			c = &cheat{simple: true}
			byIndex[idx] = c
			order = append(order, idx)
		}
		switch m[2] {
		case "desc":
			c.desc = m[3]
		case "code":
			c.code = m[3]
		case "enable":
		default:
			c.simple = false
		}
	}
	sort.Ints(order)
	out := make([]cheat, 0, len(order))
	for _, i := range order {
		out = append(out, *byIndex[i])
	}
	return out
}

func joinCodes(cheats []cheat, match func(desc string) bool) string {
	var codes []string
	seen := map[string]bool{}
	for _, c := range cheats {
		if !c.simple || c.code == "" || !match(c.desc) || seen[c.code] {
			continue
		}
		seen[c.code] = true
		codes = append(codes, c.code)
		if len(codes) == maxCheatCodes {
			break
		}
	}
	return strings.Join(codes, "+")
}

// BuildCheatFile reduces an upstream .cht file to one cheat, enabled by default, merging every
// infinite/max lives and continues code with "+".
// It returns EmptyCheatFile when the game has neither.
func BuildCheatFile(data []byte) (string, bool, bool) {
	cheats := parseCheats(data)
	lives := joinCodes(cheats, func(d string) bool {
		return livesRe.MatchString(d) && maxedRe.MatchString(d) && !notLivesRe.MatchString(d)
	})
	continues := joinCodes(cheats, func(d string) bool {
		return continuesRe.MatchString(d) && maxedRe.MatchString(d) && !notContRe.MatchString(d)
	})
	var codes, names []string
	if lives != "" {
		codes, names = append(codes, lives), append(names, CheatLives)
	}
	if continues != "" {
		codes, names = append(codes, continues), append(names, CheatContinues)
	}
	if len(codes) == 0 {
		return EmptyCheatFile, false, false
	}
	// One cheat, enabled at game start, so a single hotkey press toggles everything.
	var b strings.Builder
	fmt.Fprintf(&b, "cheats = 1\n\ncheat0_desc = %q\ncheat0_code = %q\ncheat0_enable = true\n", strings.Join(names, " + "), strings.Join(codes, "+"))
	return b.String(), lives != "", continues != ""
}

// CheatPath returns the local path of a game's generated cheat file. RetroArch auto-loads
// <cheat_database_path>/<core library name>/<content name>.cht.
func CheatPath(cheatsDir string, c library.ConsoleInfo, p library.Selection) string {
	stem := strings.TrimSuffix(filepath.Base(p.File), filepath.Ext(p.File))
	return filepath.Join(cheatsDir, c.Core, stem+".cht")
}

type cheatIndex struct {
	names  []string          // sanitized "<stem>.png" names so MatchBoxArt can be reused
	byName map[string]string // sanitized name -> upstream file name
}

func fetchCheatIndexes(ctx context.Context, client *http.Client) (map[string]cheatIndex, error) {
	var tree struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"tree"`
	}
	treeURL := fmt.Sprintf("%s/repos/libretro/libretro-database/git/trees/master?recursive=1", strings.TrimRight(GitHubAPIBase, "/"))
	if err := getJSON(ctx, client, treeURL, &tree); err != nil {
		return nil, err
	}
	out := map[string]cheatIndex{}
	for _, e := range tree.Tree {
		if e.Type != "blob" || !strings.HasPrefix(e.Path, "cht/") || !strings.HasSuffix(e.Path, ".cht") {
			continue
		}
		dir, file := path.Split(strings.TrimPrefix(e.Path, "cht/"))
		system := strings.TrimSuffix(dir, "/")
		if system == "" || strings.Contains(system, "/") {
			continue
		}
		idx := out[system]
		if idx.byName == nil {
			idx.byName = map[string]string{}
		}
		key := library.SanitizeThumbnailName(strings.TrimSuffix(file, ".cht")) + ".png"
		idx.byName[key] = file
		idx.names = append(idx.names, key)
		out[system] = idx
	}
	for k, idx := range out {
		sort.Strings(idx.names)
		out[k] = idx
	}
	return out, nil
}

// downloadCheats builds per-game lives/continues cheat files from Libretro's official
// libretro-database for every game in the export and writes a report of games without one.
func downloadCheats(client *http.Client, cheatsDir string, selections map[string][]library.Selection, workers int, dryRun bool) error {
	type job struct {
		console   library.ConsoleInfo
		pick      library.Selection
		upsteam   string
		fallbacks []string
		dest      string
	}
	var (
		jobs                   []job
		present, unmatched     int
		reportLines, noMatches []string
		existing               = map[string][2]bool{}
	)

	ctx := context.Background()
	var indexes map[string]cheatIndex
	needIndex := false
	for _, c := range library.Consoles {
		for _, p := range selections[c.Folder] {
			if _, err := os.Stat(CheatPath(cheatsDir, c, p)); err != nil {
				needIndex = true
			}
		}
	}
	if needIndex {
		var err error
		if indexes, err = fetchCheatIndexes(ctx, client); err != nil {
			return fmt.Errorf("fetch cheat index: %w", err)
		}
	}

	for _, c := range library.Consoles {
		for _, p := range selections[c.Folder] {
			dest := CheatPath(cheatsDir, c, p)
			if data, err := os.ReadFile(dest); err == nil {
				present++
				existing[dest] = [2]bool{strings.Contains(string(data), CheatLives), strings.Contains(string(data), CheatContinues)}
				continue
			}
			idx := indexes[c.System]
			match := matchCheatFile(p, idx.names)
			if match == "" {
				unmatched++
				noMatches = append(noMatches, fmt.Sprintf("%s: %s", c.Folder, p.Title))
				continue
			}
			var fallbacks []string
			for _, n := range idx.names {
				if n != match && library.Normalized(library.TitleOf(n)) == library.Normalized(library.TitleOf(match)) {
					fallbacks = append(fallbacks, idx.byName[n])
				}
			}
			jobs = append(jobs, job{console: c, pick: p, upsteam: idx.byName[match], fallbacks: fallbacks, dest: dest})
		}
	}

	if dryRun {
		fmt.Printf("Would fetch %d cheat files (%d already local, %d without upstream cheats).\n", len(jobs), present, unmatched)
		return nil
	}

	results := make([][2]bool, len(jobs))
	downloaded, err := runParallel(workers, len(jobs), func(ctx context.Context, i int) error {
		j := jobs[i]
		var content string
		var lives, continues bool
		// Try the best match first, then same-title variants (e.g. Action Replay files).
		for _, name := range append([]string{j.upsteam}, j.fallbacks...) {
			rawURL := fmt.Sprintf("%s/libretro/libretro-database/master/cht/%s/%s",
				strings.TrimRight(GitHubRawBase, "/"), url.PathEscape(j.console.System), url.PathEscape(name))
			data, err := getBytes(ctx, client, rawURL)
			if err != nil {
				return fmt.Errorf("%s/%s: %w", j.console.Folder, j.pick.Title, err)
			}
			if content, lives, continues = BuildCheatFile(data); lives || continues {
				break
			}
		}
		results[i] = [2]bool{lives, continues}
		return writeAtomic(j.dest, []byte(content))
	})
	if err != nil {
		return err
	}

	state := map[string][2]bool{}
	for d, v := range existing {
		state[d] = v
	}
	for i, j := range jobs {
		state[j.dest] = results[i]
	}
	var withLives, withContinues, total int
	for _, c := range library.Consoles {
		for _, p := range selections[c.Folder] {
			total++
			st, ok := state[CheatPath(cheatsDir, c, p)]
			if !ok {
				continue
			}
			if st[0] {
				withLives++
			}
			if st[1] {
				withContinues++
			}
			var missing []string
			if !st[0] {
				missing = append(missing, "lives")
			}
			if !st[1] {
				missing = append(missing, "continues")
			}
			if len(missing) > 0 {
				reportLines = append(reportLines, fmt.Sprintf("%s: %s -> no %s code", c.Folder, p.Title, strings.Join(missing, " or ")))
			}
		}
	}
	for _, m := range noMatches {
		reportLines = append(reportLines, m+" -> no upstream cheat file")
	}
	sort.Strings(reportLines)
	report := filepath.Join(cheatsDir, "report.txt")
	if err := writeAtomic(report, []byte(strings.Join(reportLines, "\n")+"\n")); err != nil {
		return err
	}
	fmt.Printf("Cheats: fetched %d (%d already local). Of %d games: %d with infinite lives, %d with infinite continues. Games without codes: %s\n",
		downloaded, present, total, withLives, withContinues, report)
	return nil
}

var langTagRe = regexp.MustCompile(`\s*\((?:[A-Z][a-z](?:,[A-Z][a-z])*)\)`)

// matchCheatFile prefers the upstream file for the exact ROM revision, because Game Genie
// style codes patch revision-specific bytes. No-Intro names carry language tags such as
// "(En)" that libretro-database file names omit.
func matchCheatFile(p library.Selection, names []string) string {
	for _, src := range []string{p.ArchiveMember, p.Source} {
		if src == "" {
			continue
		}
		base := filepath.Base(src)
		stem := langTagRe.ReplaceAllString(strings.TrimSuffix(base, filepath.Ext(base)), "")
		want := strings.ToLower(library.SanitizeThumbnailName(stem) + ".png")
		for _, n := range names {
			if strings.ToLower(n) == want {
				return n
			}
		}
	}
	return MatchBoxArt(p, names)
}
