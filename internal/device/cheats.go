package device

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fabiogoma/retroarch/internal/artwork"
	"github.com/fabiogoma/retroarch/internal/library"
)

// syncCheats uploads the generated per-game cheat files to <cheat_database_path>/<core>/.
// Files already on the device are never deleted; a file whose size differs from the generated
// one is renamed to a timestamped .bak name before the new version is uploaded.
func syncCheats(out io.Writer, server Remote, exportDir, cheatsDir string, workers int, dryRun, verbose bool) (int, error) {
	selections, err := library.LoadExportSelections(exportDir)
	if err != nil {
		return 0, err
	}
	var pending []uploadJob
	var groups []consoleGroup
	var totalBytes int64
	skipped, empty := 0, 0
	type replacement struct{ from, to string }
	var replaced []replacement
	queued := map[string]bool{}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, c := range library.Consoles {
		picks := selections[c.Folder]
		if len(picks) == 0 {
			continue
		}
		grp := consoleGroup{name: c.Folder}
		var remote map[string]Entry
		display := ""
		for _, p := range picks {
			local := artwork.CheatPath(cheatsDir, c, p)
			data, err := os.ReadFile(local)
			if err != nil {
				continue
			}
			if string(data) == artwork.EmptyCheatFile {
				empty++
				continue
			}
			if remote == nil {
				parts := []string{RemoteCheatsDir, c.Core}
				folder, err := server.EnsureFolder(parts, dryRun)
				if err != nil {
					return 0, err
				}
				remote = map[string]Entry{}
				if folder != "" {
					if remote, err = server.List(folder); err != nil {
						return 0, err
					}
				}
				display = folder
				if display == "" {
					display = "/" + strings.Join(parts, "/") + "/"
				}
			}
			if existing, ok := remote[filepath.Base(local)]; ok && existing.Size != nil && *existing.Size > 0 {
				if *existing.Size == int64(len(data)) {
					skipped++
					continue
				}
				if !queued[display+filepath.Base(local)] {
					queued[display+filepath.Base(local)] = true
					replaced = append(replaced, replacement{display + filepath.Base(local), display + filepath.Base(local) + "." + stamp + ".bak"})
				}
			}
			job := uploadJob{group: c.Folder, folder: display, local: local, size: int64(len(data))}
			pending = append(pending, job)
			grp.jobs = append(grp.jobs, job)
			grp.bytes += job.size
			totalBytes += job.size
		}
		if len(grp.jobs) > 0 {
			groups = append(groups, grp)
		}
	}

	if len(pending) == 0 {
		fmt.Fprintf(out, "Cheats:    up to date (%d already present, %d games without lives/continues codes)\n", skipped, empty)
		return 0, nil
	}
	if !dryRun {
		for _, r := range replaced {
			if err := server.Move(r.from, r.to); err != nil {
				return 0, err
			}
		}
		if err := uploadJobsParallel(server, pending, workers); err != nil {
			return 0, err
		}
	}
	verb := "uploaded"
	if dryRun {
		verb = "would upload"
	}
	fmt.Fprintf(out, "Cheats:    %s %d (%s), %d already present, %d replaced, %d games without codes\n", verb, len(pending), formatBytes(totalBytes), skipped, len(replaced), empty)
	writeGroupedUploads(out, groups, verbose)
	return len(pending), nil
}
