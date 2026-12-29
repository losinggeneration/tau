package session

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/paths"
)

const (
	sessionsDirName = "sessions"
	trashDirName    = ".trash"
	indexFileName   = "index.json"
	pinsFileName    = "pins.json"
)

// Storage manages session files on disk.
type Storage struct {
	baseDir string
}

// NewStorage creates a Storage rooted at <configDir>/sessions.
// The directory is created if it doesn't exist.
func NewStorage() (*Storage, error) {
	return NewStorageAt(filepath.Join(paths.ConfigDir(), sessionsDirName))
}

// NewStorageAt creates a Storage at a custom path (for testing).
func NewStorageAt(dir string) (*Storage, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}
	storage := &Storage{baseDir: dir}
	if err := storage.MigrateToCWDDirs(); err != nil {
		return nil, fmt.Errorf("migrate sessions: %w", err)
	}
	return storage, nil
}

// Dir returns the base sessions directory.
func (s *Storage) Dir() string {
	return s.baseDir
}

// TrashDir returns the .trash directory.
func (s *Storage) TrashDir() string {
	return filepath.Join(s.baseDir, trashDirName)
}

// Create creates a new session file and returns a Writer.
func (s *Storage) Create(header Header) (*Writer, error) {
	return CreateSessionFile(s.DirForCWD(header.CWD), header)
}

// List returns a summary of all sessions, reading from index.json if fresh
// or scanning files if stale.
func (s *Storage) List() ([]SessionSummary, error) {
	return s.withPins(s.listFromDir(s.baseDir, true))
}

// ListCWD returns summaries for sessions created in cwd. With the default
// scoped directory layout this scans only that cwd's session directory.
func (s *Storage) ListCWD(cwd string) ([]SessionSummary, error) {
	return s.withPins(s.listFromDir(s.DirForCWD(cwd), false))
}

// SetPinned records whether a session is pinned in the workspace list.
func (s *Storage) SetPinned(id string, pinned bool) error {
	path, err := s.resolveID(id)
	if err != nil {
		return err
	}
	header, err := ReadHeader(path)
	if err != nil {
		return fmt.Errorf("read pinned session header: %w", err)
	}
	id = header.ID
	pins, err := s.readPins()
	if err != nil {
		return err
	}
	if pinned {
		pins[id] = NewTimestamp()
	} else {
		delete(pins, id)
	}
	return s.writePins(pins)
}

// DirForCWD returns the session directory for a working directory.
func (s *Storage) DirForCWD(cwd string) string {
	return filepath.Join(s.baseDir, cwdDirName(cwd))
}

// LatestResumable returns the most recently created session that is not owned
// by another process. Returns empty string if no resumable session exists.
func (s *Storage) LatestResumable() (string, error) {
	return s.latestResumableFrom(s.List)
}

// LatestResumableCWD returns the most recent resumable session for cwd.
func (s *Storage) LatestResumableCWD(cwd string) (string, error) {
	return s.latestResumableFrom(func() ([]SessionSummary, error) { return s.ListCWD(cwd) })
}

func (s *Storage) latestResumableFrom(list func() ([]SessionSummary, error)) (string, error) {
	summaries, err := list()
	if err != nil {
		return "", fmt.Errorf("list sessions: %w", err)
	}

	for _, summary := range summaries {
		// Check if this session file is currently owned by another process
		path, err := s.resolveID(summary.ID)
		if err != nil {
			continue
		}
		ownerPath := path + ".owner"
		if _, err := os.Stat(ownerPath); err == nil {
			// Owner file exists - session is locked, skip it
			continue
		}
		// Session is not locked - it can be resumed
		return summary.ID, nil
	}

	return "", nil
}

// Import copies the session file at src into cwd's session directory and
// returns its session ID. An existing file is never overwritten: the copy
// takes the first free "<name>-N" suffix. A file already in storage is
// returned as-is. Because sessions are addressed by ID, a file whose ID
// already belongs to another stored session is refused.
func (s *Storage) Import(src, cwd string) (id string, err error) {
	src, err = filepath.Abs(src)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", src, err)
	}
	header, err := ReadHeader(src)
	if err != nil {
		return "", fmt.Errorf("read session %s: %w", src, err)
	}
	files, err := s.findSessionFiles("*.jsonl")
	if err != nil {
		return "", fmt.Errorf("search sessions: %w", err)
	}
	for _, path := range files {
		if stored, err := readCandidateHeader(path); err == nil && stored.ID == header.ID {
			if path == src {
				return header.ID, nil
			}
			return "", fmt.Errorf("session %s is already stored at %s", header.ID, path)
		}
	}
	dir := s.DirForCWD(cwd)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create session dir: %w", err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("read session %s: %w", src, err)
	}
	dst := filepath.Join(dir, filepath.Base(src))
	ext := filepath.Ext(dst)
	name := strings.TrimSuffix(dst, ext)
	for i := 1; ; i++ {
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			dst = fmt.Sprintf("%s-%d%s", name, i, ext)
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create %s: %w", dst, err)
		}
		_, err = f.Write(data)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return "", fmt.Errorf("write %s: %w", dst, err)
		}
		return header.ID, nil
	}
}

// ResolveHeader reads the header for a stored ID or unique prefix.
func (s *Storage) ResolveHeader(id string) (Header, error) {
	path, err := s.findByID(id)
	if err != nil {
		return Header{}, err
	}
	return ReadHeader(path)
}

// ErrOtherProject reports a saved session that belongs to a different project.
var ErrOtherProject = errors.New("saved session belongs to another project")

// ProjectHeader returns a saved session's header after checking that it
// belongs to project, a symlink-resolved directory. Older sessions recorded a
// relative cwd, so their project is the scoped directory they were filed in.
func (s *Storage) ProjectHeader(id, project string) (Header, error) {
	path, err := s.findByID(id)
	if err != nil {
		return Header{}, err
	}
	header, err := ReadHeader(path)
	if err != nil {
		return Header{}, err
	}
	if !filepath.IsAbs(header.CWD) {
		if filepath.Dir(path) != s.DirForCWD(project) {
			return Header{}, ErrOtherProject
		}
		return header, nil
	}
	saved, err := filepath.EvalSymlinks(header.CWD)
	if err != nil {
		return Header{}, fmt.Errorf("%w: %w", ErrOtherProject, err)
	}
	if saved != project {
		return Header{}, ErrOtherProject
	}
	return header, nil
}

// ErrSessionNotFound reports that no saved session matches an ID or prefix.
var ErrSessionNotFound = errors.New("not found")

// LocateSession finds a saved session by ID or unique prefix and returns its
// header and symlink-resolved project. Older sessions recorded a relative cwd,
// so their project comes from the directory they were filed under. hint only
// settles a filed name that matches more than one directory.
func (s *Storage) LocateSession(id, hint string) (Header, string, error) {
	path, err := s.findByID(id)
	if err != nil {
		return Header{}, "", err
	}
	header, err := ReadHeader(path)
	if err != nil {
		return Header{}, "", err
	}
	if !filepath.IsAbs(header.CWD) {
		filed := filepath.Base(filepath.Dir(path))
		if hint != "" && cwdDirName(hint) == filed {
			return header, hint, nil
		}
		projects, err := projectsForDirName(filed)
		if err != nil {
			return Header{}, "", fmt.Errorf("find project of session %s: %w", header.ID, err)
		}
		if len(projects) != 1 {
			return Header{}, "", fmt.Errorf("find project of session %s: %d directories match %s", header.ID, len(projects), filed)
		}
		return header, projects[0], nil
	}
	project, err := filepath.EvalSymlinks(header.CWD)
	if err != nil {
		return Header{}, "", fmt.Errorf("resolve project of session %s: %w", header.ID, err)
	}
	return header, project, nil
}

// CheckResumeOwner reports whether a stored session is currently owned. It
// does not claim the session; Resume must still take the writer lock.
func (s *Storage) CheckResumeOwner(id string) error {
	path, err := s.findByID(id)
	if err != nil {
		return err
	}
	return checkResumeOwner(path + ownerSuffix)
}

// Open opens an existing session for reading.
func (s *Storage) Open(id string) (*Reader, error) {
	path, err := s.resolveID(id)
	if err != nil {
		return nil, err
	}
	return ReadFile(path)
}

// Resume opens an existing session for appending. The writer owns the
// session until Close; no separate ReleaseOwner call is needed.
func (s *Storage) Resume(id string) (*Writer, error) {
	path, err := s.resolveID(id)
	if err != nil {
		return nil, err
	}
	return NewWriter(path)
}

// Delete moves a session to the trash directory.
func (s *Storage) Delete(id string) error {
	path, err := s.resolveID(id)
	if err != nil {
		return err
	}

	if err := s.moveToTrashPath(path); err != nil {
		return err
	}

	// Invalidate index cache
	s.invalidateIndex()
	return nil
}

// Restore moves a session from the trash back to the sessions directory.
func (s *Storage) Restore(id string) error {
	if id == "" {
		return errors.New("session ID must not be empty")
	}
	trashDir := s.TrashDir()

	files, err := filepath.Glob(filepath.Join(trashDir, "*.jsonl"))
	if err != nil {
		return fmt.Errorf("search trash: %w", err)
	}
	var matches, exactMatches []string
	for _, path := range files {
		header, err := ReadHeader(path)
		if err != nil {
			continue
		}
		if header.ID == id {
			exactMatches = append(exactMatches, path)
		}
		if strings.HasPrefix(header.ID, id) {
			matches = append(matches, path)
		}
	}
	if len(exactMatches) > 0 {
		matches = exactMatches
	}
	if len(matches) == 0 {
		return fmt.Errorf("session %q not found in trash", id)
	}
	if len(matches) > 1 {
		return ambiguousIDError(id, "trashed sessions", matches)
	}

	header, err := ReadHeader(matches[0])
	if err != nil {
		return fmt.Errorf("read trashed session header: %w", err)
	}
	destDir := s.DirForCWD(header.CWD)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create restore dir: %w", err)
	}
	filename, err := uniqueFilename(destDir, filepath.Base(matches[0]))
	if err != nil {
		return fmt.Errorf("restore filename: %w", err)
	}
	if err := os.Rename(matches[0], filepath.Join(destDir, filename)); err != nil {
		return fmt.Errorf("restore session: %w", err)
	}

	// Invalidate index cache
	s.invalidateIndex()
	return nil
}

// Rename changes the display name of a session.
func (s *Storage) Rename(id, newName string) error {
	path, err := s.resolveID(id)
	if err != nil {
		return err
	}

	newPath, err := RenameSession(path, newName)
	if newPath != "" {
		s.invalidateIndex()
	}
	return err
}

// MoveCWD rewrites a session's working directory and moves it into that CWD's scoped directory.
func (s *Storage) MoveCWD(id, newCWD string) (string, error) {
	path, err := s.resolveID(id)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path + ".owner"); err == nil {
		return "", fmt.Errorf("session %q is currently owned", id)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	absCWD, err := filepath.Abs(newCWD)
	if err != nil {
		return "", fmt.Errorf("resolve cwd: %w", err)
	}
	info, err := os.Stat(absCWD)
	if err != nil {
		return "", fmt.Errorf("stat cwd: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", absCWD)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	firstLineEnd := bytes.IndexByte(data, '\n')
	if firstLineEnd < 0 {
		return "", fmt.Errorf("session %q has no header line", id)
	}
	header, err := ParseHeader(data[:firstLineEnd])
	if err != nil {
		return "", err
	}
	oldCWD := header.CWD
	header.CWD = absCWD
	headerLine, err := MarshalEntry(header)
	if err != nil {
		return "", err
	}

	destDir := s.DirForCWD(absCWD)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	filename, err := uniqueFilename(destDir, filepath.Base(path))
	if err != nil {
		return "", err
	}
	dest := filepath.Join(destDir, filename)
	updated := append(append([]byte{}, headerLine...), data[firstLineEnd:]...)
	if err := os.WriteFile(dest, updated, 0o644); err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil {
		_ = os.Remove(dest)
		return "", err
	}
	s.invalidateIndex()
	return oldCWD, nil
}

// BranchTo moves the current position to a different entry by appending a
// position_change entry. New entries will be children of that entry.
func (s *Storage) BranchTo(sessionID string, branchFromID string) (err error) {
	r, err := s.Open(sessionID)
	if err != nil {
		return fmt.Errorf("open branch session: %w", err)
	}
	if r.FindByID(branchFromID) == nil && branchFromID != r.Header().ID {
		return fmt.Errorf("entry %q not found", branchFromID)
	}
	w, err := s.Resume(sessionID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()

	return w.Append(NewPositionChangeEntry(branchFromID))
}

// GetBranchEntries returns all entries from the given entry back to root,
// in chronological order. This is used for path navigation.
func (s *Storage) GetBranchEntries(sessionID string, fromID string) ([]Entry, error) {
	r, err := s.Open(sessionID)
	if err != nil {
		return nil, err
	}

	var path []Entry
	currentID := fromID

	// Build ID -> Entry map
	entries := r.Entries()
	byID := make(map[string]*Entry, len(entries))
	for i := range entries {
		byID[entries[i].ID] = &entries[i]
	}

	visited := make(map[string]bool)
	for currentID != "" {
		if visited[currentID] {
			return nil, fmt.Errorf("cycle in session branch at entry %q", currentID)
		}
		visited[currentID] = true
		// Check header first
		if currentID == r.Header().ID {
			break
		}

		e, ok := byID[currentID]
		if !ok {
			break
		}
		path = append(path, *e)

		if e.ParentID == nil {
			break
		}
		currentID = *e.ParentID
	}

	// Reverse to chronological order
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}

	return path, nil
}

// Fork creates a new session that references a parent session. The parent's
// inherited entries are copied into the new file (the branch up to atEntry,
// or the whole session when atEntry is nil) so the child is self-contained:
// resume, export, and pickers read one file and cleanup can delete parents
// without orphaning children.
func (s *Storage) Fork(parentID string, atEntry *string) (*Writer, error) {
	parentPath, err := s.resolveID(parentID)
	if err != nil {
		return nil, err
	}

	parentHeader, err := ReadHeader(parentPath)
	if err != nil {
		return nil, fmt.Errorf("read parent header: %w", err)
	}

	r, err := ReadFile(parentPath)
	if err != nil {
		return nil, fmt.Errorf("read parent for fork: %w", err)
	}
	var selected map[string]bool
	if atEntry != nil {
		if *atEntry == "" || (r.FindByID(*atEntry) == nil && *atEntry != parentHeader.ID) {
			return nil, fmt.Errorf("fork entry %q not found", *atEntry)
		}
		branch, err := s.GetBranchEntries(parentHeader.ID, *atEntry)
		if err != nil {
			return nil, fmt.Errorf("read fork branch: %w", err)
		}
		selected = make(map[string]bool, len(branch))
		for _, entry := range branch {
			selected[entry.ID] = true
		}
	}

	pid := parentHeader.ID
	header := NewHeader(parentHeader.CWD, &pid, atEntry)

	w, err := s.Create(header)
	if err != nil {
		return nil, err
	}

	copyErr := func() error {
		for _, entry := range r.Entries() {
			if selected != nil && !selected[entry.ID] {
				// Legacy summaries are detached, but still belong to their kept branch.
				legacySummary := entry.Type == EntryTypeCompaction && entry.ParentID == nil && entry.FirstKeptID != nil && selected[*entry.FirstKeptID]
				summaryUsage := entry.Type == EntryTypeCustom && entry.CustomType != nil && *entry.CustomType == SummaryUsageType && entry.ParentID != nil && selected[*entry.ParentID]
				if !legacySummary && !summaryUsage {
					continue
				}
			}
			if err := w.Append(entry); err != nil {
				return fmt.Errorf("copy fork entry: %w", err)
			}
		}
		return nil
	}()
	if copyErr != nil {
		if closeErr := w.Close(); closeErr != nil {
			return nil, errors.Join(copyErr, fmt.Errorf("close fork writer: %w", closeErr))
		}
		return nil, copyErr
	}

	// Invalidate index cache so the new session shows up in List
	s.invalidateIndex()
	return w, nil
}

// AppendSummaryUsage records billed summary usage at the session's current position.
func (s *Storage) AppendSummaryUsage(id string, usage ai.Usage) (err error) {
	w, err := s.Resume(id)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()
	reader, err := ReadFile(w.Path())
	if err != nil {
		return fmt.Errorf("read summary usage position: %w", err)
	}
	var parentID *string
	if position := reader.CurrentPosition(); position != "" {
		parentID = &position
	}
	entry, err := NewSummaryUsageEntry(parentID, usage)
	if err != nil {
		return err
	}
	if err := w.Append(entry); err != nil {
		return fmt.Errorf("append summary usage: %w", err)
	}
	return nil
}

// Compact appends a compaction entry to the session.
func (s *Storage) Compact(id string, summary string, firstKeptID string, tokensBefore, tokensAfter int) error {
	return s.CompactWithHook(id, summary, firstKeptID, tokensBefore, tokensAfter, false)
}

// CompactWithHook appends a compaction entry to the session, with control over
// whether the compaction came from a plugin hook.
func (s *Storage) CompactWithHook(id string, summary string, firstKeptID string, tokensBefore, tokensAfter int, fromHook bool) (err error) {
	w, err := s.Resume(id)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()
	reader, err := ReadFile(w.Path())
	if err != nil {
		return fmt.Errorf("read compaction position: %w", err)
	}
	entry := NewCompactionEntry(summary, firstKeptID, tokensBefore, tokensAfter, fromHook)
	if position := reader.CurrentPosition(); position != "" {
		entry.ParentID = &position
	}
	return w.Append(entry)
}

// SummarizeBranch appends a branch_summary entry.
func (s *Storage) SummarizeBranch(id, fromID, summary string) (err error) {
	w, err := s.Resume(id)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()
	reader, err := ReadFile(w.Path())
	if err != nil {
		return fmt.Errorf("read branch summary position: %w", err)
	}

	entry := NewBranchSummaryEntry(fromID, summary, false)
	if position := reader.CurrentPosition(); position != "" {
		entry.ParentID = &position
	}
	return w.Append(entry)
}

// resolveID finds the session file matching an ID (supports unique prefixes).
func (s *Storage) resolveID(id string) (string, error) {
	// A canonical ID must not resolve to an unrelated file in the CWD.
	parsed, parseErr := uuid.Parse(id)
	if parseErr != nil || parsed.String() != id {
		if st, err := os.Stat(id); err == nil && !st.IsDir() {
			return id, nil
		}
	}
	return s.findByID(id)
}

func (s *Storage) findByID(id string) (string, error) {
	matches, exactMatches, err := s.matchID(context.Background(), id)
	if err != nil {
		return "", err
	}
	if len(exactMatches) > 0 {
		matches = exactMatches
	}
	return onlyMatch(id, matches)
}

// findExactID is findByID without prefix matching. It stops when ctx is
// done.
func (s *Storage) findExactID(ctx context.Context, id string) (string, error) {
	_, exactMatches, err := s.matchID(ctx, id)
	if err != nil {
		return "", err
	}
	return onlyMatch(id, exactMatches)
}

// matchID returns the session files whose ID starts with id, and those whose
// ID is id. Subagent sessions, under a *.subagents directory, count in each
// list only when no other session does, so a subagent log copied from
// another machine never hides a session with the same ID.
func (s *Storage) matchID(ctx context.Context, id string) (matches, exactMatches []string, err error) {
	if id == "" {
		return nil, nil, errors.New("session ID must not be empty")
	}
	files, err := s.findSessionFiles("*.jsonl")
	if err != nil {
		return nil, nil, fmt.Errorf("search session: %w", err)
	}
	var subMatches, subExactMatches []string
	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		header, err := readCandidateHeader(path)
		if err != nil || !strings.HasPrefix(header.ID, id) {
			continue
		}
		if s.inSubagentsDir(path) {
			subMatches = append(subMatches, path)
			if header.ID == id {
				subExactMatches = append(subExactMatches, path)
			}
			continue
		}
		matches = append(matches, path)
		if header.ID == id {
			exactMatches = append(exactMatches, path)
		}
	}
	if len(matches) == 0 {
		matches = subMatches
	}
	if len(exactMatches) == 0 {
		exactMatches = subExactMatches
	}
	return matches, exactMatches, nil
}

// inSubagentsDir reports whether the file at path is under a *.subagents
// directory of the storage.
func (s *Storage) inSubagentsDir(path string) bool {
	rel, err := filepath.Rel(s.baseDir, filepath.Dir(path))
	if err != nil {
		return false
	}
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if strings.HasSuffix(part, subagentsDirSuffix) {
			return true
		}
	}
	return false
}

// readCandidateHeader reads the header of a file found while searching the
// storage. Unlike ReadHeader it never follows a symlink in the last
// component, never blocks on a FIFO, refuses anything that isn't a regular
// file and reads no further than the first line.
func readCandidateHeader(path string) (header Header, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Header{}, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return Header{}, err
	}
	if !info.Mode().IsRegular() {
		return Header{}, fmt.Errorf("%s isn't a regular file", path)
	}
	return readHeaderAt(f, info.Size())
}

// readHeaderAt decodes the first line of the first size bytes of r, which
// may end at size without a newline. It reads at most maxArchiveHeaderLine
// bytes.
func readHeaderAt(r io.ReaderAt, size int64) (Header, error) {
	line, err := bufio.NewReader(io.NewSectionReader(r, 0, min(size, maxArchiveHeaderLine))).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return Header{}, fmt.Errorf("read header: %w", err)
	}
	if err != nil && size > maxArchiveHeaderLine {
		return Header{}, fmt.Errorf("the header exceeds %d bytes", maxArchiveHeaderLine)
	}
	var h Header
	if err := json.Unmarshal(line, &h); err != nil {
		return Header{}, fmt.Errorf("decode header: %w", err)
	}
	return h, nil
}

func onlyMatch(id string, matches []string) (string, error) {
	if len(matches) == 0 {
		return "", fmt.Errorf("session %q %w", id, ErrSessionNotFound)
	}
	if len(matches) > 1 {
		return "", ambiguousIDError(id, "sessions", matches)
	}
	return matches[0], nil
}

// maxAmbiguousIDs bounds how many IDs an ambiguous-ID error lists.
const maxAmbiguousIDs = 10

// ambiguousIDError names the full IDs of the sessions at paths, which id
// prefixes, so the caller can pick a longer prefix.
func ambiguousIDError(id, what string, paths []string) error {
	ids := make([]string, 0, len(paths))
	for _, path := range paths {
		if header, err := readCandidateHeader(path); err == nil {
			ids = append(ids, header.ID)
		} else {
			ids = append(ids, filepath.Base(path))
		}
	}
	slices.Sort(ids)
	list := strings.Join(ids[:min(len(ids), maxAmbiguousIDs)], ", ")
	if len(ids) > maxAmbiguousIDs {
		list += fmt.Sprintf(", and %d more", len(ids)-maxAmbiguousIDs)
	}
	return fmt.Errorf("ambiguous session ID %q matches %d %s: %s", id, len(paths), what, list)
}

// projectsForDirName reverses cwdDirName by walking only directories whose
// encoded names continue the filed name.
func projectsForDirName(filed string) ([]string, error) {
	if len(filed) <= 4 || !strings.HasPrefix(filed, "--") || !strings.HasSuffix(filed, "--") {
		return nil, nil
	}
	encoded := filed[2 : len(filed)-2]
	var (
		found []string
		walk  func(dir, rest string) error
	)
	walk = func(dir, rest string) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := dirNameReplacer.Replace(entry.Name())
			next, nested := strings.CutPrefix(rest, name+"-")
			if name != rest && !nested {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			info, err := os.Stat(path)
			if err != nil || !info.IsDir() {
				continue
			}
			if name == rest {
				found = append(found, path)
			} else if err := walk(path, next); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(string(filepath.Separator), encoded); err != nil {
		return nil, err
	}
	for i, path := range found {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		found[i] = resolved
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

var dirNameReplacer = strings.NewReplacer("/", "-", `\`, "-", ":", "-")

func cwdDirName(cwd string) string {
	resolved, err := filepath.Abs(cwd)
	if err != nil || resolved == "" {
		resolved = cwd
	}
	resolved = filepath.Clean(resolved)
	trimmed := strings.TrimLeft(resolved, string(filepath.Separator)+`\`)
	if trimmed == "" || trimmed == "." {
		return "--root--"
	}
	return "--" + dirNameReplacer.Replace(trimmed) + "--"
}

// MigrateToCWDDirs moves legacy flat session files from the storage root into
// their cwd-scoped directories. After the first run the root should contain no
// JSONL files, making this effectively a cheap directory listing.
func (s *Storage) MigrateToCWDDirs() error {
	matches, err := filepath.Glob(filepath.Join(s.baseDir, "*.jsonl"))
	if err != nil {
		return fmt.Errorf("glob legacy sessions: %w", err)
	}
	for _, path := range matches {
		header, err := ReadHeader(path)
		if err != nil {
			continue
		}
		destDir := s.DirForCWD(header.CWD)
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return fmt.Errorf("create scoped session dir: %w", err)
		}
		filename, err := uniqueFilename(destDir, filepath.Base(path))
		if err != nil {
			return fmt.Errorf("session migration filename: %w", err)
		}
		dest := filepath.Join(destDir, filename)
		if err := os.Rename(path, dest); err != nil {
			return fmt.Errorf("move session %s: %w", path, err)
		}
		if err := os.Rename(path+".owner", dest+".owner"); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("move session owner %s: %w", path, err)
		}
	}
	s.invalidateIndex()
	return nil
}

func (s *Storage) findSessionFiles(pattern string) ([]string, error) {
	return s.globFiles(pattern, true)
}

func (s *Storage) ownerFiles() ([]string, error) {
	return s.globFiles("*.owner", true)
}

func (s *Storage) sessionFilesInDir(dir string, recursive bool) ([]string, error) {
	pattern := filepath.Join(dir, "*.jsonl")
	if !recursive {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("glob sessions: %w", err)
		}
		return matches, nil
	}
	return s.globFiles("*.jsonl", true)
}

func (s *Storage) globFiles(pattern string, recursive bool) ([]string, error) {
	if !recursive {
		matches, err := filepath.Glob(filepath.Join(s.baseDir, pattern))
		if err != nil {
			return nil, err
		}
		return matches, nil
	}

	var matches []string
	// Session data is never a session, though it may be JSONL.
	dataDir := filepath.Join(s.baseDir, dataDirName)
	err := filepath.WalkDir(s.baseDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("walk session path %s: %w", path, err)
		}
		if d.IsDir() {
			if name := filepath.Base(path); path == dataDir || name == trashDirName || strings.HasPrefix(name, incomingDirPrefix) {
				return filepath.SkipDir
			}
			return nil
		}
		ok, err := filepath.Match(pattern, filepath.Base(path))
		if err != nil {
			return err
		}
		if ok {
			matches = append(matches, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

// SessionSummary is a cached summary for the index file.
type SessionSummary struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Filename     string      `json:"filename"`
	CWD          string      `json:"cwd"`
	Created      string      `json:"created"`
	LastModified string      `json:"last_modified"`
	Model        string      `json:"model,omitempty"`
	Status       string      `json:"status"`
	MessageCount int         `json:"message_count"`
	Tokens       TokenCounts `json:"tokens"`
	ParentID     *string     `json:"parent_id,omitempty"`
	ParentNode   string      `json:"parent_node,omitempty"`
	FirstPrompt  string      `json:"first_prompt,omitempty"`
	Pinned       bool        `json:"pinned,omitempty"`
	PinnedAt     string      `json:"pinned_at,omitempty"`
}

func (s *Storage) scanAndIndexDir(dir string, recursive bool) ([]SessionSummary, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create session index dir: %w", err)
	}
	entries, err := s.sessionFilesInDir(dir, recursive)
	if err != nil {
		return nil, err
	}

	summaries := make([]SessionSummary, 0, len(entries))
	for _, path := range entries {
		summary, err := ReadSummary(path)
		if err != nil {
			continue // skip unreadable files
		}

		summaries = append(summaries, summary)
	}

	SortSummaries(summaries)

	if err := s.writeIndex(filepath.Join(dir, indexFileName), summaries); err != nil {
		return nil, fmt.Errorf("write session index: %w", err)
	}

	return summaries, nil
}

func (s *Storage) listFromDir(dir string, recursive bool) ([]SessionSummary, error) {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}
	indexFile := filepath.Join(dir, indexFileName)

	if summaries, err := s.readIndex(indexFile); err == nil {
		if !s.isIndexStaleDir(indexFile, dir, recursive) {
			return summaries, nil
		}
	}

	return s.scanAndIndexDir(dir, recursive)
}

func (s *Storage) withPins(summaries []SessionSummary, err error) ([]SessionSummary, error) {
	if err != nil {
		return nil, err
	}
	pins, err := s.readPins()
	if err != nil {
		return nil, err
	}
	for i := range summaries {
		if ts, ok := pins[summaries[i].ID]; ok {
			summaries[i].Pinned = true
			summaries[i].PinnedAt = ts
		}
	}
	SortSummaries(summaries)
	return summaries, nil
}

// SortSummaries orders pinned sessions first, then newest sessions.
func SortSummaries(summaries []SessionSummary) {
	slices.SortStableFunc(summaries, func(a, b SessionSummary) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		if a.Pinned && a.PinnedAt != b.PinnedAt {
			return cmp.Compare(b.PinnedAt, a.PinnedAt)
		}
		return cmp.Compare(b.Created, a.Created)
	})
}

func (s *Storage) readPins() (map[string]string, error) {
	path := filepath.Join(s.baseDir, pinsFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read pins: %w", err)
	}
	var pins map[string]string
	if err := json.Unmarshal(data, &pins); err != nil {
		return nil, fmt.Errorf("decode pins: %w", err)
	}
	if pins == nil {
		pins = map[string]string{}
	}
	return pins, nil
}

func (s *Storage) writePins(pins map[string]string) error {
	data, err := json.MarshalIndent(pins, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal pins: %w", err)
	}
	if err := os.WriteFile(filepath.Join(s.baseDir, pinsFileName), data, 0o644); err != nil {
		return fmt.Errorf("write pins: %w", err)
	}
	return nil
}

// readIndex reads the cached index file.
func (s *Storage) readIndex(path string) ([]SessionSummary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var summaries []SessionSummary
	if err := json.Unmarshal(data, &summaries); err != nil {
		return nil, err
	}
	return summaries, nil
}

// writeIndex writes the index cache file.
func (s *Storage) writeIndex(path string, summaries []SessionSummary) error {
	data, err := json.MarshalIndent(summaries, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// invalidateIndex removes index cache files so the next List() does a full
// scan. It walks and removes through the storage directory, never through a
// path that leads out of it. A cache file it can't remove is only logged:
// a stale index is rescanned when its directory changes anyway.
func (s *Storage) invalidateIndex() {
	root, err := os.OpenRoot(s.baseDir)
	if err != nil {
		slog.Debug("session index: open the session storage", "error", err)
		return
	}
	defer func() {
		if err := root.Close(); err != nil {
			slog.Debug("session index: close the session storage", "error", err)
		}
	}()
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			slog.Debug("session index: read the session storage", "path", p, "error", err)
			return nil
		}
		if d.IsDir() {
			if d.Name() == trashDirName {
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() != indexFileName {
			return nil
		}
		if err := root.Remove(filepath.FromSlash(p)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Debug("session index: remove an index", "path", p, "error", err)
		}
		return nil
	})
	if err != nil {
		slog.Debug("session index: walk the session storage", "error", err)
	}
}

func (s *Storage) isIndexStaleDir(indexFile, dir string, recursive bool) bool {
	idxInfo, err := os.Stat(indexFile)
	if err != nil {
		return true
	}

	entries, err := s.sessionFilesInDir(dir, recursive)
	if err != nil {
		return true
	}

	for _, e := range entries {
		info, err := os.Stat(e)
		if err != nil {
			continue
		}
		if info.ModTime().After(idxInfo.ModTime()) {
			return true
		}
	}
	return false
}

// CleanupStaleOwners removes .owner files whose holder is gone: unlocked
// files from crashed lock holders, and legacy PID files whose process is no
// longer running.
func (s *Storage) CleanupStaleOwners() error {
	matches, err := s.ownerFiles()
	if err != nil {
		return err
	}

	var cleanupErr error
	for _, m := range matches {
		cleanupErr = errors.Join(cleanupErr, removeStaleOwner(m))
	}
	return cleanupErr
}

// removeStaleOwner deletes the owner file while holding its lock, so a live
// claimer can never be holding the inode being removed.
func removeStaleOwner(ownerPath string) (err error) {
	f, err := os.Open(ownerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read session owner %s: %w", ownerPath, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close session owner %s: %w", ownerPath, closeErr))
		}
	}()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}
		return fmt.Errorf("lock session owner %s: %w", ownerPath, err)
	}
	same, err := sameOwnerFile(f, ownerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check session owner %s: %w", ownerPath, err)
	}
	if !same {
		return nil
	}
	pid, lockHeld, err := readOwner(f)
	if err != nil {
		return fmt.Errorf("read session owner %s: %w", ownerPath, err)
	}
	// Unlocked legacy files are kept unless their PID is known to be dead.
	if !lockHeld && (pid == 0 || isProcessRunning(pid)) {
		return nil
	}
	if err := os.Remove(ownerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale session owner %s: %w", ownerPath, err)
	}
	return nil
}

// ExportJSON exports a session as structured JSON.
func (s *Storage) ExportJSON(id string) ([]byte, error) {
	r, err := s.Open(id)
	if err != nil {
		return nil, err
	}
	return r.MarshalJSON()
}

// ExportMarkdown exports the session as Markdown. See agent/session/mdexport.go
// for the renderer that walks the full entry stream (branch summaries, model
// changes, etc., not just the active branch).
func (s *Storage) ExportMarkdown(id string) ([]byte, error) {
	r, err := s.Open(id)
	if err != nil {
		return nil, err
	}
	return RenderMarkdown(r, Options{})
}

// ExportHTML exports the session as a self-contained HTML file. See
// agent/session/htmlexport.go for the renderer.
func (s *Storage) ExportHTML(id string) ([]byte, error) {
	return s.ExportHTMLOptions(id, Options{})
}

// ExportHTMLOptions exports the session as HTML with the given options.
// Used by the CLI export command to honor --no-collapse.
func (s *Storage) ExportHTMLOptions(id string, opts Options) ([]byte, error) {
	r, err := s.Open(id)
	if err != nil {
		return nil, err
	}
	return RenderHTML(r, opts)
}

// FormatTime parses an RFC3339 timestamp and returns a human-friendly format.
func FormatTime(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return t.Format("2006-01-02 15:04:05")
}
