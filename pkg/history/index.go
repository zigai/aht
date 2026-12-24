package history

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	// indexVersion is the schema version written by indexSchema.
	indexVersion = 11
	// oldestIndexVersion is the oldest schema this build recognizes as its own;
	// older own versions are rebuilt from native history.
	oldestIndexVersion = 2
	// directoriesIndexVersion added the directories table.
	directoriesIndexVersion = 8
	// toolCallIndexVersion added stored tool calls and title search.
	toolCallIndexVersion = 9
	indexApplicationID   = 0x41485431 // ASCII "AHT1".
	// sqlitePrimaryCodeMask isolates a primary SQLite result code from extended codes.
	sqlitePrimaryCodeMask = 0xff
	minMergePages         = 16
	partsMergeFactor      = 4
	toolCallsMergeFactor  = 2
	titlesMergeFactor     = 4
)

const partIndexes = `
CREATE INDEX parts_conversation ON parts(conversation_id,role,length(CAST(body AS BLOB)));
CREATE INDEX parts_search ON parts(id,conversation_id,role);
`

// firstConversationSQL selects the first conversation row of the history f.
const firstConversationSQL = "coalesce((SELECT min(c.id) FROM conversations c WHERE c.file_id=f.id),0)"

// indexTables lists the schema's tables with the version that introduced
// each, so an older own schema is recognized before it is rebuilt.
var indexTables = []indexTable{
	{name: "directories", since: directoriesIndexVersion},
	{name: "files", since: oldestIndexVersion},
	{name: "conversations", since: oldestIndexVersion},
	{name: "parts", since: oldestIndexVersion},
	{name: "parts_fts", since: oldestIndexVersion},
	{name: "tool_calls", since: toolCallIndexVersion},
	{name: "tool_calls_fts", since: toolCallIndexVersion},
	{name: "conversation_files", since: toolCallIndexVersion},
	{name: "conversation_tools", since: toolCallIndexVersion},
	{name: "titles_fts", since: toolCallIndexVersion},
}

// indexSchema stores message parts and tool calls in separate tables that
// share one id sequence, so ids order both in transcript order. Titles have
// a full-text index of their own, keyed by conversation id. Tool calls
// keep their first maxToolCallBytes; the files they name and the tools a
// conversation invoked are kept once per conversation, folded for matching.
// parent_path is the native parent history of a child history, or empty.
var indexSchema = `
CREATE TABLE directories (
 harness TEXT NOT NULL, root TEXT NOT NULL, path TEXT NOT NULL,
 stamp TEXT NOT NULL, children TEXT NOT NULL,
 PRIMARY KEY(harness,root,path));
CREATE TABLE files (
 id INTEGER PRIMARY KEY, harness TEXT NOT NULL, path TEXT NOT NULL, parent_path TEXT NOT NULL,
 stamp TEXT NOT NULL, checkpoint TEXT NOT NULL, issues TEXT NOT NULL, omitted INTEGER NOT NULL,
 UNIQUE(harness,path));
CREATE INDEX files_parent ON files(harness,parent_path) WHERE parent_path<>'';
CREATE INDEX files_diagnostics ON files(harness) WHERE issues<>'[]' OR omitted>0;
CREATE TABLE conversations (
 id INTEGER PRIMARY KEY, file_id INTEGER NOT NULL REFERENCES files(id) ON DELETE CASCADE,
 metadata TEXT NOT NULL, session TEXT NOT NULL, cwd TEXT NOT NULL, root TEXT NOT NULL,
 started INTEGER NOT NULL, active INTEGER NOT NULL, messages INTEGER NOT NULL, branch TEXT NOT NULL,
 title TEXT NOT NULL, parent_session TEXT NOT NULL);
CREATE INDEX conversations_file ON conversations(file_id);
CREATE INDEX conversations_session ON conversations(session);
CREATE INDEX conversations_cwd ON conversations(cwd);
CREATE INDEX conversations_root ON conversations(root);
CREATE INDEX conversations_active ON conversations(active);
CREATE VIRTUAL TABLE titles_fts USING fts5(folded, content='', contentless_delete=1,
 tokenize='trigram case_sensitive 1');
CREATE TRIGGER conversations_title_delete AFTER DELETE ON conversations WHEN old.title<>'' BEGIN
 DELETE FROM titles_fts WHERE rowid=old.id; END;
CREATE TRIGGER conversations_title_update AFTER UPDATE OF title ON conversations WHEN old.title<>'' BEGIN
 DELETE FROM titles_fts WHERE rowid=old.id; END;
CREATE TABLE parts (
 id INTEGER PRIMARY KEY, conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
 role TEXT NOT NULL, body TEXT NOT NULL,
 message_id TEXT NOT NULL, line INTEGER NOT NULL, timestamp TEXT NOT NULL);
` + partIndexes + `
CREATE VIRTUAL TABLE parts_fts USING fts5(folded, content='', contentless_delete=1,
 tokenize='trigram case_sensitive 1');
CREATE TRIGGER parts_delete AFTER DELETE ON parts WHEN old.role<>'context' BEGIN
 DELETE FROM parts_fts WHERE rowid=old.id; END;
CREATE TABLE tool_calls (
 id INTEGER PRIMARY KEY, conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
 body TEXT NOT NULL, message_id TEXT NOT NULL, line INTEGER NOT NULL, timestamp TEXT NOT NULL);
CREATE INDEX tool_calls_conversation ON tool_calls(conversation_id,length(CAST(body AS BLOB)));
CREATE VIRTUAL TABLE tool_calls_fts USING fts5(folded, content='', contentless_delete=1,
 detail=none, tokenize='trigram case_sensitive 1');
CREATE TRIGGER tool_calls_delete AFTER DELETE ON tool_calls BEGIN
 DELETE FROM tool_calls_fts WHERE rowid=old.id; END;
CREATE TABLE conversation_files (
 conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE, path TEXT NOT NULL,
 PRIMARY KEY(conversation_id,path)) WITHOUT ROWID;
CREATE TABLE conversation_tools (
 conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE, name TEXT NOT NULL,
 PRIMARY KEY(conversation_id,name)) WITHOUT ROWID;
CREATE INDEX conversation_tools_name ON conversation_tools(name);
` + fmt.Sprintf("PRAGMA application_id=%d;\nPRAGMA user_version=%d;\n", indexApplicationID, indexVersion)

// dropIndexSchema removes every object of an older own schema version.
var dropIndexSchema = dropTablesSQL()

var (
	errIndexSchema = errors.New(
		"unrecognized history index; choose a new IndexPath or remove the disposable AHT index",
	)
	errIndexWAL   = errors.New("history index cannot use write-ahead logging")
	errNewerIndex = errors.New("history index was written by a newer build")
	errOlderIndex = errors.New("history index was written by an older build and must be rebuilt")
)

type indexTable struct {
	name  string
	since int
}

// historyScope is a FROM clause reading histories through the alias f, with
// its arguments.
type historyScope struct {
	clause string
	args   []any
}

// indexedFile is one history's committed index entry. resumeID is its first
// conversation row, which an append resume extends; zero means none. The
// snapshot loaded at open leaves checkpoint and resumeID unset; refresh jobs
// read them for the files they reparse.
type indexedFile struct {
	id         int64
	resumeID   int64
	harness    string
	path       string
	stamp      string
	checkpoint string
	issues     string
	omitted    int
}
type historyIndex struct {
	db                    *sql.DB
	conn                  *indexConnection
	tx                    *indexTransaction
	unavailable           error
	files                 map[string]indexedFile
	filesByHarness        map[string][]indexedFile
	candidates            map[int64]bool
	plans                 map[int64]*indexedMatches
	excluded              map[int64]bool
	titles                map[int64]titleHits
	toolHits              map[int64]toolHits
	families              *historyFamilies
	queries               *indexQueries
	seen                  map[string]bool
	sources               []Source
	sourceFilter          string
	sourceArgs            []any
	rebuilt               bool
	snapshot              bool
	wrote                 bool
	partsWrittenBytes     int
	toolCallsWrittenBytes int
	titlesWrittenBytes    int
	pendingPartsBytes     int
	pendingToolCallsBytes int
	pendingTitlesBytes    int
	listed                map[int64][]indexedConversation
	listedPruned          bool
	convFile              map[int64]int64
	convSortKey           map[int64]int64
	directories           []*directoryCache
	directorySnapshots    map[Source]*directoryCache
}

// openHistoryIndex prepares the disposable search index. An empty path uses the
// default cache under [os.UserCacheDir], whose unusable database is deleted and
// rebuilt once unless its own schema is newer. An explicit path is never moved
// aside. Unusable indexes return ErrIndexUnavailable so searches can scan native
// history; lock contention waits until the context is canceled.
func openHistoryIndex(
	ctx context.Context,
	path string,
	sources []Source,
	waiting func(),
) (*historyIndex, error) {
	cached := path == ""

	path, err := historyIndexPath(path)
	if err != nil {
		return nil, indexUnavailable(err)
	}

	index, err := openIndexDatabase(ctx, path, sources, waiting)
	if err == nil {
		return index, nil
	}

	if ctx.Err() != nil {
		return nil, fmt.Errorf("open history index: %w", ctx.Err())
	}

	if !cached || errors.Is(err, errNewerIndex) {
		return nil, indexUnavailable(err)
	}
	// The default cache is disposable: delete the unusable database and
	// rebuild it once.
	if healErr := removeIndex(path); healErr != nil {
		return nil, errors.Join(
			indexUnavailable(err),
			fmt.Errorf("remove invalid history index: %w", healErr),
		)
	}

	if index, err = openIndexDatabase(ctx, path, sources, waiting); err != nil {
		return nil, indexUnavailable(fmt.Errorf("rebuild history index: %w", err))
	}

	return index, nil
}

// openIndexReader opens an existing current index for reading without
// creating, upgrading, or refreshing it, and without loading its histories.
func openIndexReader(
	ctx context.Context,
	path string,
	sources []Source,
	waiting func(),
) (*historyIndex, error) {
	path, err := historyIndexPath(path)
	if err != nil {
		return nil, indexUnavailable(err)
	}

	if _, err := os.Stat(path); err != nil {
		return nil, indexUnavailable(fmt.Errorf("open history index: %w", err))
	}

	index, err := connectHistoryIndex(ctx, path, sources, waiting)
	if err != nil {
		return nil, indexUnavailable(err)
	}

	index.snapshot = true

	if err := index.loadCurrentSnapshot(ctx); err != nil {
		return nil, indexUnavailable(errors.Join(err, index.close(ctx)))
	}

	return index, nil
}

func (index *historyIndex) loadCurrentSnapshot(ctx context.Context) error {
	appID, version, err := readIndexSchema(ctx, index.conn.queryRow)
	if err != nil {
		return err
	}

	switch {
	case appID == indexApplicationID && version > indexVersion:
		return errNewerIndex
	case rebuildableIndexSchema(appID, version) && version < indexVersion:
		return errOlderIndex
	case appID != indexApplicationID || version != indexVersion:
		return errIndexSchema
	}

	if err := index.validateSchemaTables(ctx, version); err != nil {
		return err
	}

	index.directorySnapshots = map[Source]*directoryCache{}

	return nil
}

func historyIndexPath(path string) (string, error) {
	if path == "" {
		root, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("locate history index: %w", err)
		}

		path = filepath.Join(root, "aht", "history-v1.sqlite")
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve history index: %w", err)
	}

	return path, nil
}

// openIndexDatabase opens an existing index database, creating an empty one when
// the file holds no tables yet.
func openIndexDatabase(
	ctx context.Context,
	path string,
	sources []Source,
	waiting func(),
) (*historyIndex, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create history index directory: %w", err)
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open history index: %w", err)
	}

	if err = file.Close(); err != nil {
		return nil, fmt.Errorf("close history index file: %w", err)
	}

	index, err := connectHistoryIndex(ctx, path, sources, waiting)
	if err != nil {
		return nil, err
	}

	if err = index.initialize(ctx, sources); err != nil {
		return nil, errors.Join(err, index.close(ctx))
	}

	return index, nil
}

// connectHistoryIndex connects to the database at path without inspecting it.
func connectHistoryIndex(
	ctx context.Context,
	path string,
	sources []Source,
	waiting func(),
) (*historyIndex, error) {
	var uri url.URL

	uri.Scheme, uri.Path = "file", path
	uri.RawQuery = url.Values{
		"_pragma": {"foreign_keys(1)", "busy_timeout(100)", "synchronous(NORMAL)"},
	}.Encode()
	// One connection keeps refresh transactions serialized per process while WAL
	// lets other readers keep the last committed snapshot.
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open history index database: %w", err)
	}

	db.SetMaxOpenConns(1)

	index := new(historyIndex)
	index.db = db
	index.sources = sources
	index.sourceFilter, index.sourceArgs = sourceSQL(sources, "f")
	index.files, index.seen = map[string]indexedFile{}, map[string]bool{}

	index.candidates, index.plans, index.excluded = map[int64]bool{}, map[int64]*indexedMatches{}, map[int64]bool{}
	index.titles, index.toolHits = map[int64]titleHits{}, map[int64]toolHits{}

	if err = index.connect(ctx, waiting); err != nil {
		return nil, errors.Join(err, index.close(ctx))
	}

	return index, nil
}

// connect pins the index's single connection: reads nest inside each other, so
// they must not compete for a pooled connection.
func (index *historyIndex) connect(ctx context.Context, waiting func()) error {
	conn, err := retryIndex(ctx, waiting, func() (*sql.Conn, error) { return index.db.Conn(ctx) })
	if err != nil {
		return fmt.Errorf("connect history index: %w", err)
	}

	index.conn = &indexConnection{Conn: conn, onWait: waiting}

	return nil
}

func (index *historyIndex) initialize(ctx context.Context, sources []Source) error {
	if err := index.ensureSchema(ctx); err != nil {
		return err
	}

	if err := index.enableWAL(ctx); err != nil {
		return err
	}

	if err := index.loadSnapshot(ctx, sources); err != nil {
		if isIndexContentFailure(err) {
			return schemaFailure(err)
		}

		return err
	}

	return nil
}

func (index *historyIndex) loadSnapshot(ctx context.Context, sources []Source) (err error) {
	if _, err = index.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return fmt.Errorf("begin history index snapshot: %w", err)
	}

	tx := &indexTransaction{indexConnection: index.conn}

	finished := false
	defer func() {
		if !finished {
			err = errors.Join(err, tx.Rollback(ctx))
		}
	}()

	// Cached directory stamps and their file lists must describe the same commit.
	if err := index.loadFiles(ctx, historyScope{clause: "", args: nil}, ""); err != nil {
		return err
	}

	index.directorySnapshots = make(map[Source]*directoryCache, len(sources))
	for _, source := range sources {
		cache, readErr := index.loadDirectories(ctx, source)
		if readErr != nil {
			return readErr
		}

		index.directorySnapshots[source] = cache
	}

	finished = true

	return tx.Commit(ctx)
}

// ensureSchema validates the on-disk schema, creating it when the file holds no
// tables and replacing an older own version, which is rebuilt from native history.
func (index *historyIndex) ensureSchema(ctx context.Context) error {
	appID, version, err := readIndexSchema(ctx, index.conn.queryRow)
	if err != nil {
		return err
	}

	if appID == indexApplicationID && version > indexVersion {
		return errNewerIndex
	}

	if rebuildableIndexSchema(appID, version) {
		if err := index.validateSchemaTables(ctx, version); err != nil {
			return err
		}

		if version == indexVersion {
			return nil
		}
	} else if version != 0 || appID != 0 {
		return errIndexSchema
	}

	return index.writeSchema(ctx, version == 0 && appID == 0)
}

// writeSchema creates or rebuilds the schema. A fresh file first chooses
// incremental auto-vacuum, which must happen before the first table exists and
// outside a transaction; on a file that already has tables the pragma changes
// nothing until a VACUUM.
func (index *historyIndex) writeSchema(ctx context.Context, fresh bool) error {
	if fresh {
		if _, err := index.conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return index.failure(fmt.Errorf("configure history index: %w", err))
		}
	}

	tx, err := index.conn.begin(ctx)
	if err != nil {
		return index.failure(fmt.Errorf("create history index: %w", err))
	}

	if err = index.createSchema(ctx, tx); err != nil {
		return errors.Join(err, tx.Rollback(ctx))
	}

	if err = tx.Commit(ctx); err != nil {
		return index.failure(fmt.Errorf("create history index: %w", err))
	}

	if index.rebuilt {
		index.compactRebuilt(ctx)
	}

	return nil
}

// compactRebuilt enables incremental vacuum on a rebuilt older schema, which
// only a VACUUM can apply, and returns the dropped tables' pages to the file
// system. The new tables are empty, so the VACUUM is quick. It is best-effort
// and skips the busy retries: while another connection keeps the database
// busy, the index stays correct and only keeps its free pages.
func (index *historyIndex) compactRebuilt(ctx context.Context) {
	_, _ = index.conn.Conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL; VACUUM")
}

// maintain runs after a refresh that wrote: it merges full-text segments with
// work in proportion to the text stored in each full-text table and returns
// free pages to the file system.
func (index *historyIndex) maintain(ctx context.Context) error {
	if !index.wrote {
		return nil
	}

	if index.partsWrittenBytes > 0 || index.toolCallsWrittenBytes > 0 ||
		index.titlesWrittenBytes > 0 {
		var pageSize int
		if err := index.conn.queryRow("PRAGMA page_size").Scan(ctx, &pageSize); err != nil {
			return index.failure(fmt.Errorf("read history index page size: %w", err))
		}

		pageSize = max(pageSize, 1)

		for _, target := range []struct {
			table  string
			bytes  int
			factor int
		}{
			{"parts_fts", index.partsWrittenBytes, partsMergeFactor},
			{"tool_calls_fts", index.toolCallsWrittenBytes, toolCallsMergeFactor},
			{"titles_fts", index.titlesWrittenBytes, titlesMergeFactor},
		} {
			if target.bytes <= 0 {
				continue
			}

			pages := max(minMergePages, (target.bytes*target.factor)/pageSize)
			if _, err := index.conn.ExecContext(
				ctx,
				"INSERT INTO "+target.table+"("+target.table+", rank) VALUES('merge', ?)",
				-pages,
			); err != nil {
				return index.failure(fmt.Errorf("merge history index: %w", err))
			}
		}
	}

	var freelist int
	if err := index.conn.queryRow("PRAGMA freelist_count").Scan(ctx, &freelist); err != nil {
		return index.failure(fmt.Errorf("read history index freelist: %w", err))
	}

	if freelist > 0 {
		if _, err := index.conn.ExecContext(ctx, "PRAGMA incremental_vacuum"); err != nil {
			return index.failure(fmt.Errorf("vacuum history index: %w", err))
		}
	}

	return nil
}

func (index *historyIndex) validateSchemaTables(ctx context.Context, version int) error {
	var count int
	if err := index.conn.queryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND "+
		"name IN ("+indexTableList()+")").
		Scan(ctx, &count); err != nil {
		if isIndexContentFailure(err) {
			return schemaFailure(err)
		}

		return fmt.Errorf("inspect history index tables: %w", err)
	}

	required := 0

	for _, table := range indexTables {
		if table.since <= version {
			required++
		}
	}

	if count < required {
		return errIndexSchema
	}

	var foreignCount int
	if err := index.conn.queryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND "+
		"name NOT LIKE 'sqlite_%' AND name NOT IN ("+indexTableList()+") AND name "+
		"NOT LIKE 'parts_fts_%' AND name NOT LIKE 'tool_calls_fts_%' AND name NOT LIKE 'titles_fts_%'").
		Scan(ctx, &foreignCount); err != nil {
		if isIndexContentFailure(err) {
			return schemaFailure(err)
		}

		return fmt.Errorf("inspect history index foreign tables: %w", err)
	}

	if foreignCount != 0 {
		return errIndexSchema
	}

	return nil
}

// createSchema creates the index schema inside the caller's write transaction:
// the emptiness and version checks happen under the write lock, so concurrent
// searches observe one creator instead of racing to create the same tables.
func (index *historyIndex) createSchema(ctx context.Context, tx *indexTransaction) error {
	appID, version, err := readIndexSchema(ctx, tx.queryRow)
	if err != nil {
		return err
	}

	switch {
	case appID == indexApplicationID && version > indexVersion:
		return errNewerIndex
	case version == indexVersion && appID == indexApplicationID:
		return nil
	case rebuildableIndexSchema(appID, version):
		index.rebuilt = true

		if _, err := tx.ExecContext(ctx, dropIndexSchema+indexSchema); err != nil {
			return fmt.Errorf("rebuild history index: %w", err)
		}

		return nil
	case version != 0 || appID != 0:
		return errIndexSchema
	}

	if err := index.inspectSchemaEmptiness(ctx, tx); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, indexSchema); err != nil {
		return fmt.Errorf("create history index: %w", err)
	}

	return nil
}

// readIndexSchema reads the application ID and schema version in one statement,
// so a concurrent creator's commit cannot pair one value with the other's
// previous state.
func readIndexSchema(
	ctx context.Context,
	queryRow func(string, ...any) *indexRow,
) (int, int, error) {
	var appID, version int
	if err := queryRow(
		"SELECT a.application_id, v.user_version FROM pragma_application_id a, pragma_user_version v",
	).Scan(ctx, &appID, &version); err != nil {
		if isIndexContentFailure(err) {
			return 0, 0, schemaFailure(err)
		}

		return 0, 0, fmt.Errorf("read history index schema version: %w", err)
	}

	return appID, version, nil
}

func (index *historyIndex) inspectSchemaEmptiness(ctx context.Context, tx *indexTransaction) error {
	var tables int
	if err := tx.queryRow("SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").
		Scan(ctx, &tables); err != nil {
		if isIndexContentFailure(err) {
			return schemaFailure(err)
		}

		return fmt.Errorf("inspect history index: %w", err)
	}

	if tables != 0 {
		return errIndexSchema
	}

	return nil
}

// enableWAL makes readers independent of the per-file refresh transactions.
// synchronous(NORMAL) is sufficient for a disposable index: a lost commit is
// rebuilt from native history, which is never in this database. The conversion
// happens after the schema is recognized, so a database this build does not own
// is never modified.
func (index *historyIndex) enableWAL(ctx context.Context) error {
	var mode string
	if err := index.conn.queryRow("PRAGMA journal_mode=WAL").Scan(ctx, &mode); err != nil {
		return index.failure(fmt.Errorf("enable history index WAL: %w", err))
	}

	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("%w: journal mode %q", errIndexWAL, mode)
	}

	return nil
}

// loadFiles loads the selected histories that satisfy the optional
// predicate, read through the files alias f of from, which defaults to the
// whole table.
func (index *historyIndex) loadFiles(
	ctx context.Context,
	from historyScope,
	predicate string,
) error {
	return index.loadFilesFiltered(ctx, from, predicate, true)
}

func (index *historyIndex) buildLoadFilesQuery(
	from historyScope,
	predicate string,
	applySourceFilter bool,
) (string, []any) {
	if from.clause == "" {
		from.clause = "files f"
	}

	base := "SELECT f.id,f.harness,f.path,f.stamp,f.issues,f.omitted FROM " + from.clause
	if applySourceFilter {
		query := base + " WHERE " + index.sourceFilter
		if predicate != "" {
			query += " AND (" + predicate + ")"
		}

		return query, slices.Concat(from.args, index.sourceArgs)
	}

	if predicate != "" {
		base += " WHERE " + predicate
	}

	return base, from.args
}

func (index *historyIndex) loadFilesFiltered(
	ctx context.Context,
	from historyScope,
	predicate string,
	applySourceFilter bool,
) (err error) {
	query, args := index.buildLoadFilesQuery(from, predicate, applySourceFilter)

	rows, err := index.conn.QueryContext(ctx, query, args...)
	if err != nil {
		if isIndexContentFailure(err) || indexSQLiteCode(err) == sqlite3.SQLITE_ERROR {
			return schemaFailure(err)
		}

		return fmt.Errorf("read indexed histories: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var file indexedFile
		if err = rows.Scan(
			&file.id,
			&file.harness,
			&file.path,
			&file.stamp,
			&file.issues,
			&file.omitted,
		); err != nil {
			return fmt.Errorf("read indexed file: %w", err)
		}

		index.recordLoadedFile(file)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read indexed files: %w", err)
	}

	return nil
}

func (index *historyIndex) recordLoadedFile(file indexedFile) {
	key := file.harness + "\x00" + file.path
	if _, existed := index.files[key]; !existed {
		if index.filesByHarness == nil {
			index.filesByHarness = map[string][]indexedFile{}
		}

		index.filesByHarness[file.harness] = append(index.filesByHarness[file.harness], file)
	}

	index.files[key] = file
}

// loadCheckpoint reads the append checkpoint and first conversation row of a
// history the snapshot loaded without them. A history removed since then has
// neither, so it is parsed whole.
func (index *historyIndex) loadCheckpoint(ctx context.Context, file *indexedFile) error {
	err := index.conn.queryRow(
		"SELECT coalesce((SELECT checkpoint FROM files WHERE id=?1),''),"+
			"coalesce((SELECT min(id) FROM conversations WHERE file_id=?1),0)",
		file.id,
	).Scan(ctx, &file.checkpoint, &file.resumeID)
	if err != nil {
		return index.failure(fmt.Errorf("read history checkpoint: %w", err))
	}

	return nil
}

func (index *historyIndex) beginWrite(ctx context.Context) error {
	tx, err := index.conn.begin(ctx)
	if err != nil {
		return index.failure(err)
	}

	index.tx = tx

	return nil
}

// endWrite commits an open refresh transaction.
func (index *historyIndex) endWrite(ctx context.Context) error {
	tx := index.tx

	index.tx = nil
	if tx == nil {
		return nil
	}

	if err := tx.Commit(ctx); err != nil {
		return index.failure(fmt.Errorf("commit history index: %w", err))
	}

	index.wrote = true
	index.partsWrittenBytes += index.pendingPartsBytes
	index.toolCallsWrittenBytes += index.pendingToolCallsBytes
	index.titlesWrittenBytes += index.pendingTitlesBytes
	index.pendingPartsBytes = 0
	index.pendingToolCallsBytes = 0
	index.pendingTitlesBytes = 0

	return nil
}

// rollbackWrite discards an open refresh transaction, keeping the previous
// committed index visible.
func (index *historyIndex) rollbackWrite(ctx context.Context) error {
	tx := index.tx

	index.tx = nil
	index.pendingPartsBytes = 0
	index.pendingToolCallsBytes = 0
	index.pendingTitlesBytes = 0

	if tx == nil {
		return nil
	}

	return tx.Rollback(ctx)
}

func (index *historyIndex) failure(err error) error {
	if !isIndexContentFailure(err) {
		return err
	}

	index.unavailable = errors.Join(index.unavailable, ErrIndexUnavailable, err)

	return index.unavailable
}

// commit removes rows of histories that vanished since they were indexed. A warm
// search has nothing to delete and therefore takes no write lock at all; a
// snapshot search never writes.
func (index *historyIndex) commit(ctx context.Context) error {
	if index.unavailable != nil {
		return index.unavailable
	}

	if index.snapshot {
		return nil
	}

	var vanished []Source

	for key, file := range index.files {
		if index.seen[key] {
			continue
		}

		if _, err := os.Stat(file.path); errors.Is(err, os.ErrNotExist) {
			vanished = append(
				vanished,
				Source{Harness: registry.Harness(file.harness), Path: file.path},
			)
		}
	}

	if len(vanished) == 0 {
		return index.saveDirectories(ctx)
	}

	slices.SortFunc(vanished, func(a, b Source) int {
		if byHarness := cmp.Compare(a.Harness, b.Harness); byHarness != 0 {
			return byHarness
		}

		return cmp.Compare(a.Path, b.Path)
	})

	if err := index.beginWrite(ctx); err != nil {
		return err
	}

	for _, source := range vanished {
		if _, err := index.tx.ExecContext(
			ctx,
			"DELETE FROM files WHERE harness=? AND path=?",
			source.Harness,
			source.Path,
		); err != nil {
			return errors.Join(
				index.failure(fmt.Errorf("remove deleted indexed history: %w", err)),
				index.rollbackWrite(ctx),
			)
		}
	}

	if err := index.endWrite(ctx); err != nil {
		return err
	}

	return index.saveDirectories(ctx)
}

func (index *historyIndex) close(ctx context.Context) error {
	var err error
	if index.queries != nil {
		err = index.queries.close()
	}

	err = errors.Join(err, index.rollbackWrite(ctx))
	if index.conn != nil {
		err = errors.Join(err, closeConn(index.conn.Conn))
	}

	if index.db != nil {
		err = errors.Join(err, index.db.Close())
	}

	if err != nil {
		return fmt.Errorf("close history index: %w", err)
	}

	return nil
}

func (index *historyIndex) reportIssues(
	s *indexScan,
	source Source,
	file indexedFile,
	selected map[string]bool,
) {
	var issues []Issue
	if err := json.Unmarshal([]byte(file.issues), &issues); err != nil {
		s.issue(source, file.path, fmt.Errorf("decode history index issues: %w", err))
		return
	}

	for position := range issues {
		issues[position].Source = source
	}

	s.reportIssues(file.path, issues, file.omitted, selected)
}

// indexUnavailable reports an unusable index, keeping the underlying cause
// inspectable through [errors.Is].
func indexUnavailable(err error) error {
	return errors.Join(ErrIndexUnavailable, err)
}

// isIndexBusy reports lock contention, including extended busy codes.
func isIndexBusy(err error) bool {
	switch indexSQLiteCode(err) {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
		return true
	default:
		return false
	}
}

// isIndexContentFailure reports a file whose contents cannot be the index, as
// opposed to a filesystem or locking failure.
func isIndexContentFailure(err error) bool {
	switch indexSQLiteCode(err) {
	case sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT:
		return true
	default:
		return false
	}
}

// indexSQLiteCode extracts the primary SQLite result code, or zero.
func indexSQLiteCode(err error) int {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return 0
	}

	return sqliteErr.Code() & sqlitePrimaryCodeMask
}

// schemaFailure reports a database that is not a usable index while keeping the
// underlying database error.
func schemaFailure(err error) error {
	return fmt.Errorf("%w: %w", errIndexSchema, err)
}

// closeConn returns a pinned connection to its pool, tolerating a closed one.
func closeConn(conn *sql.Conn) error {
	if err := conn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		return fmt.Errorf("close history index connection: %w", err)
	}

	return nil
}

// removeIndex deletes an unusable cache database with its journals.
func removeIndex(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove unusable history index: %w", err)
		}
	}

	return nil
}

func cleanIndexDir(path string) string {
	if path == "" {
		return ""
	}

	return filepath.Clean(path)
}

func directorySQL(dirs []string) (string, []any) {
	if len(dirs) == 0 {
		return "1", nil
	}

	predicates := make([]string, 0, len(dirs))

	var args []any

	for _, dir := range dirs {
		dir = filepath.Clean(dir)
		prefix, upper := subtreeBounds(dir)

		predicates = append(
			predicates,
			"(c.cwd=? OR (c.cwd>=? AND c.cwd<?) OR c.root=? OR (c.root>=? AND c.root<?))",
		)
		args = append(args, dir, prefix, upper, dir, prefix, upper)
	}

	return "(" + strings.Join(predicates, " OR ") + ")", args
}

// sourceSQL restricts both cached file metadata and candidate conversations to
// the selected native sources, reading histories through the files alias. Nil
// is reserved for internal unscoped index use; an empty selection must not load
// or clean up unrelated histories.
func sourceSQL(sources []Source, alias string) (string, []any) {
	if sources == nil {
		return "1", nil
	}

	if len(sources) == 0 {
		return "0", nil
	}

	filters := make([]string, 0, len(sources))

	var args []any

	for _, source := range sources {
		prefix, upper := subtreeBounds(source.Path)

		filters = append(
			filters,
			"("+alias+".harness=? AND ("+alias+".path=? OR ("+alias+".path>=? AND "+alias+".path<?)))",
		)
		args = append(args, source.Harness, source.Path, prefix, upper)
	}

	return "(" + strings.Join(filters, " OR ") + ")", args
}

func rebuildableIndexSchema(appID int, version int) bool {
	return appID == indexApplicationID && version >= oldestIndexVersion && version <= indexVersion
}

func dropTablesSQL() string {
	var statements strings.Builder

	statements.WriteString(
		"DROP TRIGGER IF EXISTS parts_insert;\nDROP TRIGGER IF EXISTS parts_delete;\n" +
			"DROP TRIGGER IF EXISTS tool_calls_delete;\nDROP TRIGGER IF EXISTS conversations_title_delete;\n" +
			"DROP TRIGGER IF EXISTS conversations_title_update;\n",
	)

	for _, table := range slices.Backward(indexTables) {
		statements.WriteString("DROP TABLE IF EXISTS " + table.name + ";\n")
	}

	return statements.String()
}

func indexTableList() string {
	quoted := make([]string, len(indexTables))
	for i, table := range indexTables {
		quoted[i] = "'" + table.name + "'"
	}

	return strings.Join(quoted, ",")
}

func subtreeBounds(path string) (string, string) {
	prefix := strings.TrimRight(path, string(filepath.Separator)) + string(filepath.Separator)
	return prefix, prefix[:len(prefix)-1] + string(filepath.Separator+1)
}
