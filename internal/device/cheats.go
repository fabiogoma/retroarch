package device

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/fabiogoma/retroarch/internal/artwork"
	"github.com/fabiogoma/retroarch/internal/library"
)

// syncCheats uploads the generated per-game cheat files to <cheat_database_path>/<core>/.
// It is additive: files already on the device are never replaced or deleted.
func syncCheats(out io.Writer, server Remote, exportDir, cheatsDir string, workers int, dryRun, verbose bool) (int, error) {
	selections, err := library.LoadExportSelections(exportDir)
	if err != nil {
		return 0, err
	}
	var pending []uploadJob
	var groups []consoleGroup
	var totalBytes int64
	skipped, empty := 0, 0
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
				skipped++
				continue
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
		if err := uploadJobsParallel(server, pending, workers); err != nil {
			return 0, err
		}
	}
	verb := "uploaded"
	if dryRun {
		verb = "would upload"
	}
	fmt.Fprintf(out, "Cheats:    %s %d (%s), %d already present, %d games without codes\n", verb, len(pending), formatBytes(totalBytes), skipped, empty)
	writeGroupedUploads(out, groups, verbose)
	return len(pending), nil
}
