package history

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const maxOpenRootDepth = 32

type indexedDirectory struct {
	stamp    string
	children []string
	files    []string
}

type directoryCache struct {
	source   Source
	previous map[string]indexedDirectory
	current  map[string]indexedDirectory
	files    map[string][]string
}

type directoryEntry struct {
	name  string
	isDir bool
}

type directoryChange struct {
	source    Source
	path      string
	directory *indexedDirectory
}

type directoryScan struct {
	check       func(context.Context) error
	issue       func(Source, string, error)
	visit       func(Source, string, fs.DirEntry) (bool, bool)
	selectFiles func(Source, []string) []string
}

func (index *historyIndex) loadDirectories(
	ctx context.Context,
	source Source,
) (_ *directoryCache, err error) {
	cache := &directoryCache{
		source:   source,
		previous: map[string]indexedDirectory{},
		current:  map[string]indexedDirectory{},
		files:    map[string][]string{},
	}

	rows, err := index.conn.QueryContext(
		ctx,
		"SELECT path,stamp,children FROM directories WHERE harness=? AND root=?",
		source.Harness,
		source.Path,
	)
	if err != nil {
		return nil, fmt.Errorf("read indexed directories: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var (
			path, children string
			directory      indexedDirectory
		)
		if err := rows.Scan(&path, &directory.stamp, &children); err != nil {
			return nil, fmt.Errorf("read indexed directory: %w", err)
		}

		if err := json.Unmarshal([]byte(children), &directory.children); err != nil {
			return nil, fmt.Errorf("decode indexed child directories: %w", err)
		}

		cache.previous[path] = directory
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read indexed directories: %w", err)
	}

	prefix, upper := subtreeBounds(source.Path)
	for _, file := range index.filesByHarness[string(source.Harness)] {
		if file.path < prefix || file.path >= upper {
			continue
		}

		relative := file.path[len(prefix):]
		if relative == "" {
			continue
		}

		parent := filepath.Dir(relative)
		cache.files[parent] = append(cache.files[parent], filepath.Base(relative))
	}

	return cache, nil
}

type directoryWalker struct {
	cache    *directoryCache
	scan     directoryScan
	root     *os.Root
	formatOf func(string) transcript.Format
	files    []historyFile
}

type walkFrame struct {
	parent     *os.Root
	dirRoot    *os.Root
	readTarget string
	path       string
	name       string
	depth      int
}

func (index *historyIndex) walkDirectory(
	ctx context.Context,
	scan directoryScan,
	source Source,
	root *os.Root,
) []historyFile {
	cache := index.directorySnapshots[source]
	index.directories = append(index.directories, cache)

	return cache.walk(ctx, scan, root)
}

func (cache *directoryCache) walk(
	ctx context.Context,
	scan directoryScan,
	root *os.Root,
) []historyFile {
	walker := directoryWalker{
		cache:    cache,
		scan:     scan,
		root:     root,
		formatOf: adapters.TranscriptFor(cache.source.Harness).Format,
		files:    nil,
	}
	walker.walkIn(ctx, root, ".", ".", 0)

	return walker.files
}

func (w *directoryWalker) openWalkRoot(
	parent *os.Root,
	path string,
	name string,
	depth int,
	needOpen bool,
) (*os.Root, string, func()) {
	noop := func() {}
	if !needOpen {
		return w.root, path, noop
	}

	if name == "." {
		return parent, ".", noop
	}

	if depth >= maxOpenRootDepth {
		return w.root, path, noop
	}

	sub, err := parent.OpenRoot(name)
	if err != nil {
		return w.root, path, noop
	}

	return sub, ".", func() { _ = sub.Close() }
}

func (w *directoryWalker) walkIn(
	ctx context.Context,
	parent *os.Root,
	path string,
	name string,
	depth int,
) {
	if w.scan.check(ctx) != nil {
		return
	}

	info, err := parent.Lstat(name)
	if err != nil {
		w.scan.issue(w.cache.source, filepath.Join(w.cache.source.Path, path), err)
		return
	}

	if !info.IsDir() {
		return
	}

	directory, cached := w.cache.cached(path, info)
	needOpen := !cached || len(directory.children) > 0 ||
		(w.cache.previous != nil && len(directory.files) > 1)

	dirRoot, readTarget, closeRoot := w.openWalkRoot(parent, path, name, depth, needOpen)
	defer closeRoot()

	if !cached {
		directory, err = w.readDir(dirRoot, readTarget, path, info)
		if err != nil {
			w.scan.issue(w.cache.source, filepath.Join(w.cache.source.Path, path), err)
			return
		}
	}

	w.cache.current[path] = directory
	entries := sortedDirectoryEntries(directory)
	frame := walkFrame{
		parent:     parent,
		dirRoot:    dirRoot,
		readTarget: readTarget,
		path:       path,
		name:       name,
		depth:      depth,
	}

	for _, entry := range entries {
		if w.scan.check(ctx) != nil {
			return
		}

		w.walkEntry(ctx, frame, entry)
	}
}

func sortedDirectoryEntries(directory indexedDirectory) []directoryEntry {
	entries := make([]directoryEntry, 0, len(directory.children)+len(directory.files))
	for _, entryName := range directory.children {
		entries = append(entries, directoryEntry{name: entryName, isDir: true})
	}

	for _, entryName := range directory.files {
		entries = append(entries, directoryEntry{name: entryName, isDir: false})
	}

	slices.SortFunc(
		entries,
		func(left, right directoryEntry) int { return cmp.Compare(left.name, right.name) },
	)

	return entries
}

func (w *directoryWalker) walkEntry(
	ctx context.Context,
	frame walkFrame,
	entry directoryEntry,
) {
	child := filepath.Join(frame.path, entry.name)
	if entry.isDir {
		nextParent, nextName := frame.dirRoot, entry.name
		if frame.dirRoot == w.root && frame.readTarget != "." {
			nextParent, nextName = w.root, child
		}

		w.walkIn(ctx, nextParent, child, nextName, frame.depth+1)

		return
	}

	fileInfo := w.statWalkFile(frame, entry.name, child)
	w.files = append(
		w.files,
		rootFileWithInfo(w.cache.source.Harness, w.root, w.cache.source.Path, child, fileInfo),
	)
}

func (w *directoryWalker) statWalkFile(
	frame walkFrame,
	entryName string,
	child string,
) os.FileInfo {
	if w.cache.previous == nil || w.formatOf(child) == transcript.FormatDatabase {
		return nil
	}

	statRoot, statTarget := frame.dirRoot, entryName
	if frame.dirRoot == w.root && frame.readTarget != "." {
		statTarget = child

		if frame.name != "." && frame.parent != w.root {
			statRoot = frame.parent
			statTarget = filepath.Join(frame.name, entryName)
		}
	}

	info, err := statRoot.Stat(statTarget)
	if err != nil {
		return nil
	}

	return info
}

func (cache *directoryCache) cached(path string, info os.FileInfo) (indexedDirectory, bool) {
	stamp := stampFile(info)
	if info.ModTime().Nanosecond() == 0 {
		stamp = ""
	}

	if previous, ok := cache.previous[path]; ok && stamp != "" && previous.stamp == stamp {
		if readable(filepath.Join(cache.source.Path, path)) {
			previous.files = cache.files[path]
			return previous, true
		}
	}

	return indexedDirectory{}, false
}

func (w *directoryWalker) readDir(
	dirRoot *os.Root,
	readTarget string,
	path string,
	info os.FileInfo,
) (indexedDirectory, error) {
	stamp := stampFile(info)
	if info.ModTime().Nanosecond() == 0 {
		stamp = ""
	}

	entries, err := fs.ReadDir(dirRoot.FS(), readTarget)
	if err != nil {
		return indexedDirectory{}, fmt.Errorf("read history directory: %w", err)
	}

	directory := indexedDirectory{stamp: stamp, children: nil, files: nil}

	for _, entry := range entries {
		skip, process := w.scan.visit(
			w.cache.source,
			filepath.Join(path, entry.Name()),
			entry,
		)
		if entry.IsDir() && !skip {
			directory.children = append(directory.children, entry.Name())
		} else if process {
			directory.files = append(directory.files, entry.Name())
		}
	}

	directory.files = w.scan.filterFiles(w.cache.source, directory.files)

	return directory, nil
}

func (scan directoryScan) filterFiles(source Source, files []string) []string {
	if scan.selectFiles == nil || len(files) <= 1 {
		return files
	}

	return scan.selectFiles(source, files)
}

func (cache *directoryCache) changes(index *historyIndex) []directoryChange {
	var changes []directoryChange

	for path, directory := range cache.current {
		previous, exists := cache.previous[path]
		if !cache.complete(index, path, directory.files) {
			if exists {
				changes = append(
					changes,
					directoryChange{source: cache.source, path: path, directory: nil},
				)
			}

			continue
		}

		if !exists || directory.stamp != previous.stamp ||
			!slices.Equal(directory.children, previous.children) {
			changes = append(
				changes,
				directoryChange{source: cache.source, path: path, directory: &directory},
			)
		}
	}

	for path := range cache.previous {
		if cache.vanished(path) {
			changes = append(
				changes,
				directoryChange{source: cache.source, path: path, directory: nil},
			)
		}
	}

	return changes
}

func (cache *directoryCache) complete(index *historyIndex, path string, files []string) bool {
	for _, name := range files {
		if _, ok := index.files[fileKey(cache.source, filepath.Join(cache.source.Path, path, name))]; !ok {
			return false
		}
	}

	return true
}

func (cache *directoryCache) vanished(path string) bool {
	if _, ok := cache.current[path]; ok {
		return false
	}

	info, err := os.Stat(filepath.Join(cache.source.Path, path))

	return errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir())
}

func (index *historyIndex) saveDirectories(ctx context.Context) error {
	changes := make([]directoryChange, 0, len(index.directories))
	for _, cache := range index.directories {
		changes = append(changes, cache.changes(index)...)
	}

	if len(changes) == 0 {
		return nil
	}

	if err := index.beginWrite(ctx); err != nil {
		return err
	}

	for _, change := range changes {
		if err := index.writeDirectory(ctx, change); err != nil {
			return errors.Join(err, index.rollbackWrite(ctx))
		}
	}

	return index.endWrite(ctx)
}

func (index *historyIndex) writeDirectory(ctx context.Context, change directoryChange) error {
	if change.directory == nil {
		if _, err := index.tx.ExecContext(
			ctx,
			"DELETE FROM directories WHERE harness=? AND root=? AND path=?",
			change.source.Harness,
			change.source.Path,
			change.path,
		); err != nil {
			return index.failure(fmt.Errorf("remove indexed directory: %w", err))
		}

		return nil
	}

	children, err := json.Marshal(change.directory.children)
	if err != nil {
		return fmt.Errorf("encode indexed child directories: %w", err)
	}

	if _, err := index.tx.ExecContext(
		ctx,
		"INSERT INTO directories(harness,root,path,stamp,children) "+
			"VALUES(?,?,?,?,?) ON CONFLICT(harness,root,path) DO UPDATE "+
			"SET stamp=excluded.stamp,children=excluded.children",
		change.source.Harness,
		change.source.Path,
		change.path,
		change.directory.stamp,
		string(children),
	); err != nil {
		return index.failure(fmt.Errorf("save indexed directory: %w", err))
	}

	return nil
}

func (index *historyIndex) forgetDirectories(source Source) {
	index.directories = append(index.directories, index.directorySnapshots[source])
}
