package device

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fabiogoma/retroarch/internal/util"
)

// SavesOptions controls backing up or restoring /saves and /states.
type SavesOptions struct {
	BackupDir string // root directory containing timestamped snapshots
	Dir       string // optional explicit target (backup) or source (restore) directory
	Workers   int
	DryRun    bool
	Verbose   bool
	Out       io.Writer
}

type remoteSaveFile struct {
	root   string // RemoteSavesDir or RemoteStatesDir
	remote string // e.g. /saves/Snes9x/Super Mario World.srm
	rel    string // e.g. saves/Snes9x/Super Mario World.srm
	size   int64
}

// BackupSaves recursively downloads /saves and /states from the Apple TV RetroArch
// web server into a timestamped local snapshot directory.
func BackupSaves(server Remote, o SavesOptions) (string, error) {
	if o.Workers < 1 {
		o.Workers = 4
	}
	out := o.Out
	if out == nil {
		out = os.Stdout
	}
	targetDir := o.Dir
	if targetDir == "" {
		targetDir = filepath.Join(o.BackupDir, time.Now().UTC().Format("20060102T150405Z"))
	}

	rootListing, err := server.List("/")
	if err != nil {
		return "", fmt.Errorf("list device root: %w", err)
	}

	var files []remoteSaveFile
	var totalBytes int64
	countsByRoot := map[string]int{}
	bytesByRoot := map[string]int64{}

	for _, dirName := range []string{RemoteSavesDir, RemoteStatesDir} {
		if dirName == "" {
			continue
		}
		entry, ok := rootListing[dirName]
		if !ok || entry.Size != nil || !strings.HasSuffix(entry.Path, "/") {
			continue
		}
		found, err := walkRemoteFiles(server, dirName, entry.Path)
		if err != nil {
			return "", fmt.Errorf("walk /%s: %w", dirName, err)
		}
		for _, f := range found {
			files = append(files, f)
			totalBytes += f.size
			countsByRoot[dirName]++
			bytesByRoot[dirName] += f.size
		}
	}

	if len(files) == 0 {
		fmt.Fprintf(out, "Saves backup: no save files or save states found on %s\n", server.URL())
		return "", nil
	}

	sort.Slice(files, func(i, j int) bool { return files[i].remote < files[j].remote })

	if o.DryRun {
		fmt.Fprintf(out, "Saves backup (dry-run) <- %s\n", server.URL())
		fmt.Fprintf(out, "  would download %d file(s) (%s) -> %s\n", len(files), formatBytes(totalBytes), targetDir)
		writeSaveBreakdown(out, countsByRoot, bytesByRoot, files, o.Verbose, "<-")
		return targetDir, nil
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}

	if err := runParallel(o.Workers, len(files), func(_ context.Context, i int) error {
		f := files[i]
		dst := filepath.Join(targetDir, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		tmp := dst + ".tmp"
		fh, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		n, _, dlErr := server.Download(f.remote, fh)
		closeErr := fh.Close()
		if dlErr != nil {
			os.Remove(tmp)
			return fmt.Errorf("download %s: %w", f.remote, dlErr)
		}
		if closeErr != nil {
			os.Remove(tmp)
			return closeErr
		}
		if f.size >= 0 && n != f.size {
			os.Remove(tmp)
			return fmt.Errorf("download %s: size mismatch (got %d, want %d)", f.remote, n, f.size)
		}
		return os.Rename(tmp, dst)
	}); err != nil {
		return "", err
	}

	fmt.Fprintf(out, "Saves backup <- %s\n", server.URL())
	fmt.Fprintf(out, "  downloaded %d file(s) (%s) -> %s\n", len(files), formatBytes(totalBytes), targetDir)
	writeSaveBreakdown(out, countsByRoot, bytesByRoot, files, o.Verbose, "<-")
	return targetDir, nil
}

// LatestSavesBackup returns the most recent timestamped snapshot directory under backupRoot.
func LatestSavesBackup(backupRoot string) (string, error) {
	entries, err := os.ReadDir(backupRoot)
	if err != nil {
		return "", fmt.Errorf("read saves backup directory %s: %w", backupRoot, err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) == 0 {
		return "", fmt.Errorf("no saves backups found in %s (run `saves backup` first)", backupRoot)
	}
	sort.Strings(dirs)
	return filepath.Join(backupRoot, dirs[len(dirs)-1]), nil
}

// RestoreSaves uploads backed-up /saves and /states files to the Apple TV RetroArch
// web server, skipping identical files and safely replacing modified ones.
func RestoreSaves(server Remote, o SavesOptions) error {
	if o.Workers < 1 {
		o.Workers = 4
	}
	out := o.Out
	if out == nil {
		out = os.Stdout
	}
	sourceDir := o.Dir
	if sourceDir == "" {
		var err error
		sourceDir, err = LatestSavesBackup(o.BackupDir)
		if err != nil {
			return err
		}
	}

	allowedRoots := map[string]bool{}
	if RemoteSavesDir != "" {
		allowedRoots[RemoteSavesDir] = true
	}
	if RemoteStatesDir != "" {
		allowedRoots[RemoteStatesDir] = true
	}

	type localSaveFile struct {
		root   string
		local  string
		remote string
		folder string
		parts  []string
		size   int64
	}
	var locals []localSaveFile
	err := filepath.WalkDir(sourceDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if d.Name() == ".DS_Store" || strings.HasSuffix(d.Name(), ".tmp") {
			return nil
		}
		if !util.SafeName(d.Name()) {
			return fmt.Errorf("invalid save filename: %q", d.Name())
		}
		rel, err := filepath.Rel(sourceDir, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		top := strings.SplitN(slashRel, "/", 2)[0]
		if !allowedRoots[top] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		remotePath := "/" + slashRel
		dirParts := strings.Split(strings.Trim(path.Dir(remotePath), "/"), "/")
		locals = append(locals, localSaveFile{
			root:   top,
			local:  p,
			remote: remotePath,
			folder: "/" + strings.Join(dirParts, "/") + "/",
			parts:  dirParts,
			size:   info.Size(),
		})
		return nil
	})
	if err != nil {
		return err
	}
	if len(locals) == 0 {
		return fmt.Errorf("no save files or save states found in %s", sourceDir)
	}
	sort.Slice(locals, func(i, j int) bool { return locals[i].remote < locals[j].remote })

	folderListings := map[string]map[string]Entry{}
	var newJobs []uploadJob
	var replaceList []localSaveFile
	var totalBytes int64
	skipped := 0

	for _, f := range locals {
		listing, seen := folderListings[f.folder]
		if !seen {
			ensured, err := server.EnsureFolder(f.parts, o.DryRun)
			if err != nil {
				return err
			}
			listing = map[string]Entry{}
			if ensured != "" {
				if listing, err = server.List(ensured); err != nil {
					return err
				}
			}
			folderListings[f.folder] = listing
		}
		name := path.Base(f.remote)
		existing, exists := listing[name]
		if exists && existing.Size != nil && *existing.Size == f.size {
			localSum, err := util.FileSHA256(f.local)
			if err != nil {
				return err
			}
			_, remoteSum, err := remoteDigest(server, f.remote)
			if err != nil {
				return err
			}
			if localSum == remoteSum {
				skipped++
				continue
			}
		}
		if exists {
			replaceList = append(replaceList, f)
		} else {
			newJobs = append(newJobs, uploadJob{
				group:  f.root,
				folder: f.folder,
				local:  f.local,
				size:   f.size,
			})
		}
		totalBytes += f.size
	}

	totalChanges := len(newJobs) + len(replaceList)
	if o.DryRun {
		fmt.Fprintf(out, "Saves restore (dry-run) -> %s (from %s)\n", server.URL(), sourceDir)
	} else {
		fmt.Fprintf(out, "Saves restore -> %s (from %s)\n", server.URL(), sourceDir)
	}
	if totalChanges == 0 {
		fmt.Fprintf(out, "  up to date (%d identical)\n", skipped)
		return nil
	}

	if !o.DryRun {
		if err := uploadJobsParallel(server, newJobs, o.Workers); err != nil {
			return err
		}
		for _, f := range replaceList {
			data, err := os.ReadFile(f.local)
			if err != nil {
				return err
			}
			if err := replaceRemoteFile(server, f.remote, data, "pre-restore"); err != nil {
				return err
			}
		}
	}

	verb := "restored"
	if o.DryRun {
		verb = "would restore"
	}
	fmt.Fprintf(out, "  %s %d file(s) (%s), %d identical\n", verb, totalChanges, formatBytes(totalBytes), skipped)
	if o.Verbose {
		for _, j := range newJobs {
			fmt.Fprintf(out, "  + %s%s (%s)\n", j.folder, filepath.Base(j.local), formatBytes(j.size))
		}
		for _, f := range replaceList {
			fmt.Fprintf(out, "  ~ %s (%s)\n", f.remote, formatBytes(f.size))
		}
	}
	if !o.DryRun {
		fmt.Fprintln(out, "Restart RetroArch (or run Settings -> Saving -> Cloud Sync -> Sync Now) so restored saves sync to iCloud.")
	}
	return nil
}

func walkRemoteFiles(server Remote, rootName, folder string) ([]remoteSaveFile, error) {
	listing, err := server.List(folder)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(listing))
	for name := range listing {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []remoteSaveFile
	for _, name := range names {
		if name == ".DS_Store" || strings.Contains(name, ".pre-restore-") || strings.Contains(name, ".backup-") {
			continue
		}
		e := listing[name]
		if e.Size == nil && strings.HasSuffix(e.Path, "/") {
			sub, err := walkRemoteFiles(server, rootName, e.Path)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			continue
		}
		if e.Size == nil {
			continue
		}
		out = append(out, remoteSaveFile{
			root:   rootName,
			remote: e.Path,
			rel:    strings.TrimPrefix(e.Path, "/"),
			size:   *e.Size,
		})
	}
	return out, nil
}

func writeSaveBreakdown(out io.Writer, counts map[string]int, sizes map[string]int64, files []remoteSaveFile, verbose bool, arrow string) {
	for _, root := range []string{RemoteSavesDir, RemoteStatesDir} {
		if n := counts[root]; n > 0 {
			fmt.Fprintf(out, "  /%-10s %d file(s) (%s)\n", root, n, formatBytes(sizes[root]))
		}
	}
	if verbose {
		for _, f := range files {
			fmt.Fprintf(out, "    %s %s (%s)\n", arrow, f.remote, formatBytes(f.size))
		}
	}
}
