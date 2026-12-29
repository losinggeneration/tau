package session

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	archiveSessionName  = "session.jsonl"
	archiveSubagentsDir = "subagents"
	archiveDataDir      = "data"
	subagentsDirSuffix  = ".subagents"
	dataDirName         = ".data"
	// incomingDirPrefix names the staging directories ImportArchive makes
	// in the storage base. Session discovery skips them.
	incomingDirPrefix = ".incoming-"

	maxArchiveNameBytes  = 4096
	maxArchiveNameParts  = 16
	maxArchiveHeaderLine = 1 << 20
	// maxArchivePadding is how many zero bytes may follow an archive's end
	// marker: tar programs pad an archive to a record of 10240 bytes.
	maxArchivePadding = 10240
	tarBlockSize      = 512
	// staleStagingAge is how old a staging directory must be before an
	// import takes it for one a killed import left behind.
	staleStagingAge = 24 * time.Hour
)

// Limits of an archive ImportArchive accepts. They are variables so that
// tests can lower them.
var (
	maxArchiveEntries       = 20000
	maxArchiveBytes   int64 = 4 << 30
)

// afterPlaced runs after each part of an imported session is in place.
// Tests replace it to make placement fail there.
var afterPlaced = func(string) error { return nil }

// linkFile hard links oldname to newname in root. Tests replace it to act
// as a filesystem without hard links.
var linkFile = func(root *os.Root, oldname, newname string) error {
	return root.Link(oldname, newname)
}

// errNotRegular reports a file the archive leaves out because it isn't a
// regular file once open, or isn't the file the name leads to.
var errNotRegular = errors.New("not a regular file")

// Imported is a session ImportArchive stored.
type Imported struct {
	// ID is the new session's ID.
	ID string
	// Bytes is the file content the archive held.
	Bytes int64
}

// ExportArchive writes the saved session whose ID is exactly id, of the
// project cwd, to w as a tar stream: the session file as session.jsonl, the
// files under its <id>.subagents directory under subagents/, and the files
// under .data/<id> in the storage under data/. Symlinks and other files that
// aren't regular are left out. A JSONL file is copied up to its last
// complete line, so a session that is being written to is copied as it
// stands. It returns the bytes of file content written.
//
// The session belongs to cwd, an absolute and clean path, when its header
// records cwd, or, for an older header with a relative directory, when it
// is filed under DirForCWD(cwd). An unknown ID is an error wrapping
// ErrSessionNotFound; another project's session is ErrOtherProject.
//
// Every file is read through the storage directory, never through a path
// that leads out of it.
func (s *Storage) ExportArchive(ctx context.Context, id, cwd string, w io.Writer) (written int64, err error) {
	err = s.withProjectSession(ctx, id, cwd, func(root *os.Root, session projectSession) error {
		tw := tar.NewWriter(w)
		n, err := writeArchiveEntry(tw, session.file, session.info, session.size, session.name, archiveSessionName)
		written += n
		if err != nil {
			return err
		}
		for _, tree := range []struct{ dir, prefix string }{
			{path.Join(path.Dir(session.name), id+subagentsDirSuffix), archiveSubagentsDir},
			{dataDirName + "/" + id, archiveDataDir},
		} {
			n, err := addArchiveTree(ctx, tw, root, tree.dir, tree.prefix)
			written += n
			if err != nil {
				return err
			}
		}
		if err := tw.Close(); err != nil {
			return fmt.Errorf("finish the session archive: %w", err)
		}
		return nil
	})
	return written, err
}

// ProjectSession checks that the saved session whose ID is exactly id
// belongs to the project cwd, by the rule ExportArchive follows. An unknown
// ID is an error wrapping ErrSessionNotFound; another project's session is
// ErrOtherProject. The file is opened through the storage directory without
// following a symlink or blocking on a FIFO.
func (s *Storage) ProjectSession(ctx context.Context, id, cwd string) error {
	return s.withProjectSession(ctx, id, cwd, func(*os.Root, projectSession) error { return nil })
}

// projectSession is a saved session's file, open, that withProjectSession
// found.
type projectSession struct {
	file *os.File
	info fs.FileInfo
	// name is the file's slash-separated path in the storage.
	name string
	// size is the length of the file up to its last complete line.
	size int64
}

// withProjectSession runs fn with the storage directory and the open file of
// the saved session whose ID is exactly id, once the header read from that
// open file shows the session is id's and belongs to cwd, an absolute and
// clean path.
func (s *Storage) withProjectSession(ctx context.Context, id, cwd string, fn func(*os.Root, projectSession) error) (err error) {
	if err := checkArchiveCWD(cwd); err != nil {
		return err
	}
	if id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("session %q %w", id, ErrSessionNotFound)
	}
	sessionPath, err := s.findExactID(ctx, id)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(s.baseDir, sessionPath)
	if err != nil {
		return fmt.Errorf("locate session %s: %w", id, err)
	}
	root, err := os.OpenRoot(s.baseDir)
	if err != nil {
		return fmt.Errorf("open the session storage: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the session storage: %w", closeErr))
		}
	}()
	name := filepath.ToSlash(rel)
	f, info, err := openArchiveFile(ctx, root, name)
	if errors.Is(err, errNotRegular) {
		return fmt.Errorf("session %q %w", id, ErrSessionNotFound)
	}
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}()
	size, err := completeLinesSize(f, info.Size())
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	header, err := readHeaderAt(f, size)
	if err != nil {
		return fmt.Errorf("read session %s: %w", id, err)
	}
	if header.ID != id {
		return fmt.Errorf("session %q %w", id, ErrSessionNotFound)
	}
	if !s.belongsTo(filepath.Join(s.baseDir, rel), header, cwd) {
		return fmt.Errorf("session %s: %w", id, ErrOtherProject)
	}
	return fn(root, projectSession{file: f, info: info, name: name, size: size})
}

func (s *Storage) belongsTo(sessionPath string, header Header, cwd string) bool {
	if !filepath.IsAbs(header.CWD) {
		return filepath.Dir(sessionPath) == s.DirForCWD(cwd)
	}
	return filepath.Clean(header.CWD) == cwd
}

func checkArchiveCWD(cwd string) error {
	if !filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd {
		return fmt.Errorf("project directory %q must be an absolute, clean path", cwd)
	}
	return nil
}

// addArchiveTree adds every regular file under dir, a slash-separated path
// under root that may be missing, as prefix/<path relative to dir>.
func addArchiveTree(ctx context.Context, tw *tar.Writer, root *os.Root, dir, prefix string) (int64, error) {
	info, err := root.Lstat(filepath.FromSlash(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", dir, err)
	}
	if !info.IsDir() {
		return 0, nil
	}
	var written int64
	err = fs.WalkDir(root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipDir
			}
			return fmt.Errorf("read %s: %w", p, err)
		}
		if p == dir && !d.IsDir() {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		n, err := addArchiveFile(ctx, tw, root, p, prefix+"/"+strings.TrimPrefix(p, dir+"/"))
		written += n
		return err
	})
	return written, err
}

// addArchiveFile adds the file at name, a slash-separated path under root,
// as entry. One openArchiveFile refuses as not regular is left out. The
// size is fixed when the file is opened, cut back to the last complete line
// for a JSONL file.
func addArchiveFile(ctx context.Context, tw *tar.Writer, root *os.Root, name, entry string) (n int64, err error) {
	f, info, err := openArchiveFile(ctx, root, name)
	if errors.Is(err, errNotRegular) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}()
	size := info.Size()
	if strings.HasSuffix(entry, ".jsonl") {
		if size, err = completeLinesSize(f, size); err != nil {
			return 0, fmt.Errorf("read %s: %w", name, err)
		}
	}
	return writeArchiveEntry(tw, f, info, size, name, entry)
}

// openArchiveFile opens name, a slash-separated path under root, and returns
// it with what it is once open. The open resolves a symlink in the last
// component within root, so the name is looked at again without following
// it: a symlink there, a file that isn't regular once open, or an open file
// that isn't the one the name leads to is refused with an error wrapping
// errNotRegular, as is a name that is gone by then.
func openArchiveFile(ctx context.Context, root *os.Root, name string) (_ *os.File, _ fs.FileInfo, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// O_NONBLOCK keeps a FIFO swapped in after the walk from blocking the open.
	f, err := root.OpenFile(filepath.FromSlash(name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		if err == nil {
			return
		}
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	linfo, err := root.Lstat(filepath.FromSlash(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", name, err)
	}
	if linfo.Mode()&fs.ModeSymlink != 0 || !os.SameFile(linfo, info) {
		return nil, nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	return f, info, nil
}

// writeArchiveEntry adds the first size bytes of f, opened as name, as
// entry.
func writeArchiveEntry(tw *tar.Writer, f *os.File, info fs.FileInfo, size int64, name, entry string) (int64, error) {
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: entry, Size: size, Mode: 0o600, ModTime: info.ModTime()}
	if err := tw.WriteHeader(hdr); err != nil {
		return 0, fmt.Errorf("add %s to the session archive: %w", entry, err)
	}
	n, err := io.Copy(tw, io.NewSectionReader(f, 0, size))
	if err != nil {
		return n, fmt.Errorf("copy %s: %w", name, err)
	}
	if n < size {
		return n, fmt.Errorf("copy %s: the file shrank while it was copied", name)
	}
	return n, nil
}

// completeLinesSize returns the length of the first size bytes of f up to
// and including their last newline.
func completeLinesSize(f *os.File, size int64) (int64, error) {
	buf := make([]byte, 32<<10)
	for end := size; end > 0; {
		start := max(end-int64(len(buf)), 0)
		chunk := buf[:end-start]
		if n, err := f.ReadAt(chunk, start); n < len(chunk) {
			return 0, cmp.Or(err, io.ErrUnexpectedEOF)
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// ImportArchive reads a tar stream that ExportArchive wrote and stores it as
// a new session of the project cwd, an absolute and clean path. The new
// session gets a fresh ID and a header that keeps the archived session's
// name and format version and records it, and parentNode, as its parent;
// every line after the header is copied unchanged. The subagent and data
// files land under the new ID.
//
// The archive must start with session.jsonl and hold only regular files
// with clean relative names under subagents/ or data/. Nothing is stored
// when it is refused: the files are staged in a directory inside the storage
// and moved into place only once the whole archive was read. Every file is
// written through the storage directory, never through a path that leads
// out of it, and a directory the files go into that is a symlink is
// refused. Staging directories older than a day, left by an import that
// was killed, are removed first, as far as they can be.
func (s *Storage) ImportArchive(ctx context.Context, cwd, parentNode string, r io.Reader) (_ Imported, err error) {
	if err := checkArchiveCWD(cwd); err != nil {
		return Imported{}, err
	}
	root, err := os.OpenRoot(s.baseDir)
	if err != nil {
		return Imported{}, fmt.Errorf("open the session storage: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the session storage: %w", closeErr))
		}
	}()
	if err := removeStaleStaging(root, time.Now()); err != nil {
		slog.Debug("session import: remove stale staging directories", "error", err)
	}
	stagingPath, err := os.MkdirTemp(s.baseDir, incomingDirPrefix+"*")
	if err != nil {
		return Imported{}, fmt.Errorf("create a staging directory: %w", err)
	}
	staging := filepath.Base(stagingPath)
	defer func() {
		if removeErr := root.RemoveAll(staging); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove the staging directory: %w", removeErr))
		}
	}()
	staged, err := stageArchive(ctx, root, staging, cwd, parentNode, r)
	if err != nil {
		return Imported{}, err
	}
	if err := s.placeArchive(root, staging, staged.header, staged.session); err != nil {
		return Imported{}, err
	}
	s.invalidateIndex()
	return Imported{ID: staged.header.ID, Bytes: staged.total}, nil
}

// removeStaleStaging removes the staging directories in root that are older
// than staleStagingAge. One it fails to remove doesn't stop it from
// removing the others.
func removeStaleStaging(root *os.Root, now time.Time) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return fmt.Errorf("read the session storage: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, incomingDirPrefix) {
			continue
		}
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("stat staging directory %s: %w", name, err))
			continue
		}
		if !info.IsDir() || now.Sub(info.ModTime()) < staleStagingAge {
			continue
		}
		if err := root.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove stale staging directory %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// stagedArchive is what stageArchive wrote.
type stagedArchive struct {
	// header is the new session's header.
	header Header
	// session is the staged session file as it was written.
	session fs.FileInfo
	// total is the archive's content bytes.
	total int64
}

// stageArchive writes the archive's files into staging, a directory in base.
func stageArchive(ctx context.Context, base *os.Root, staging, cwd, parentNode string, r io.Reader) (_ stagedArchive, err error) {
	root, err := base.OpenRoot(staging)
	if err != nil {
		return stagedArchive{}, fmt.Errorf("open the staging directory: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the staging directory: %w", closeErr))
		}
	}()
	counted := &countingReader{r: r}
	tr := tar.NewReader(counted)
	seen := make(map[string]bool)
	var staged stagedArchive
	for entries := 0; ; entries++ {
		if err := ctx.Err(); err != nil {
			return stagedArchive{}, err
		}
		start := counted.n
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if entries == 0 {
				return stagedArchive{}, errors.New("the session archive is empty")
			}
			// A stream cut off between entries reads as a clean end without
			// the two zero blocks of the end marker.
			if counted.n-start < 2*tarBlockSize {
				return stagedArchive{}, errors.New("the session archive ends early")
			}
			break
		}
		// An insecure name comes with its header, and checkArchiveEntry
		// refuses it.
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return stagedArchive{}, fmt.Errorf("read the session archive: %w", err)
		}
		if entries >= maxArchiveEntries {
			return stagedArchive{}, fmt.Errorf("the session archive has more than %d entries", maxArchiveEntries)
		}
		if err := checkArchiveEntry(hdr, seen); err != nil {
			return stagedArchive{}, err
		}
		switch {
		case entries == 0 && hdr.Name != archiveSessionName:
			return stagedArchive{}, fmt.Errorf("the session archive starts with %q, not %s", hdr.Name, archiveSessionName)
		case entries > 0 && !archivePart(hdr.Name):
			return stagedArchive{}, fmt.Errorf("the session archive has an unexpected entry %q", hdr.Name)
		}
		if hdr.Size > maxArchiveBytes-staged.total {
			return stagedArchive{}, fmt.Errorf("the session archive holds more than %d bytes", maxArchiveBytes)
		}
		staged.total += hdr.Size
		if entries == 0 {
			if staged.header, staged.session, err = stageSession(root, tr, cwd, parentNode); err != nil {
				return stagedArchive{}, err
			}
			continue
		}
		if _, err := writeStaged(root, hdr.Name, tr); err != nil {
			return stagedArchive{}, err
		}
	}
	if err := checkArchivePadding(counted); err != nil {
		return stagedArchive{}, err
	}
	return staged, nil
}

func checkArchiveEntry(hdr *tar.Header, seen map[string]bool) error {
	if err := checkArchiveName(hdr.Name); err != nil {
		return err
	}
	if hdr.Typeflag != tar.TypeReg {
		return fmt.Errorf("session archive entry %q isn't a regular file", hdr.Name)
	}
	if seen[hdr.Name] {
		return fmt.Errorf("session archive entry %q appears twice", hdr.Name)
	}
	seen[hdr.Name] = true
	return nil
}

func checkArchiveName(name string) error {
	if name == "" || len(name) > maxArchiveNameBytes {
		return fmt.Errorf("session archive entry names must have 1 to %d bytes", maxArchiveNameBytes)
	}
	if path.IsAbs(name) || path.Clean(name) != name {
		return fmt.Errorf("session archive entry %q isn't a clean relative name", name)
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxArchiveNameParts {
		return fmt.Errorf("session archive entry %q is more than %d levels deep", name, maxArchiveNameParts)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("session archive entry %q isn't a clean relative name", name)
		}
	}
	return nil
}

// archivePart reports whether name is a subagent or data file.
func archivePart(name string) bool {
	top, _, ok := strings.Cut(name, "/")
	return ok && (top == archiveSubagentsDir || top == archiveDataDir)
}

// stageSession writes session.jsonl from r with a new header in place of
// the archived one, and returns the new header and the file it wrote.
func stageSession(root *os.Root, r io.Reader, cwd, parentNode string) (Header, fs.FileInfo, error) {
	br := bufio.NewReader(r)
	line, err := readArchiveHeaderLine(br)
	if err != nil {
		return Header{}, nil, err
	}
	source, err := ParseHeader(line)
	if err != nil {
		return Header{}, nil, fmt.Errorf("the archived session: %w", err)
	}
	if source.ID == "" {
		return Header{}, nil, errors.New("the archived session's header has no ID")
	}
	if source.Version < 0 || source.Version > CurrentSessionVersion {
		return Header{}, nil, fmt.Errorf("the archived session has format version %d; this build reads up to %d", source.Version, CurrentSessionVersion)
	}
	parent := source.ID
	header := NewHeader(cwd, &parent, nil, source.Name)
	header.Version = source.Version
	header.ParentNode = parentNode
	encoded, err := MarshalEntry(header)
	if err != nil {
		return Header{}, nil, err
	}
	content := io.MultiReader(bytes.NewReader(append(encoded, '\n')), br)
	info, err := writeStaged(root, archiveSessionName, content)
	if err != nil {
		return Header{}, nil, err
	}
	return header, info, nil
}

func readArchiveHeaderLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		line = append(line, frag...)
		if len(line) > maxArchiveHeaderLine {
			return nil, fmt.Errorf("the archived session's header exceeds %d bytes", maxArchiveHeaderLine)
		}
		switch {
		case err == nil:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return nil, errors.New("the archived session has no complete header line")
		default:
			return nil, fmt.Errorf("read the archived session: %w", err)
		}
	}
}

// writeStaged creates name, a slash-separated path, under root with r's
// content, and returns what the file it wrote is.
func writeStaged(root *os.Root, name string, r io.Reader) (_ fs.FileInfo, err error) {
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(filepath.FromSlash(dir), 0o700); err != nil {
			return nil, fmt.Errorf("stage %s: %w", name, err)
		}
	}
	f, err := root.OpenFile(filepath.FromSlash(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("stage %s: %w", name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close staged %s: %w", name, closeErr))
		}
	}()
	if _, err := io.Copy(f, r); err != nil {
		return nil, fmt.Errorf("stage %s: %w", name, err)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat staged %s: %w", name, err)
	}
	return info, nil
}

// checkArchivePadding reads what follows the end marker, which may only be
// a record's padding of zero bytes.
func checkArchivePadding(r io.Reader) error {
	rest, err := io.ReadAll(io.LimitReader(r, maxArchivePadding+1))
	if err != nil {
		return fmt.Errorf("read the end of the session archive: %w", err)
	}
	if len(rest) > maxArchivePadding || len(bytes.TrimLeft(rest, "\x00")) > 0 {
		return errors.New("the session archive has data after its end")
	}
	return nil
}

// placeArchive links the staged session file, which was session when it
// was written, into place, then moves the staged subagent and data
// directories beside it, all through root, where staging is. The session
// file goes first so that orphan cleanup never takes the new session's data
// while it is placed. On failure it removes everything it placed.
func (s *Storage) placeArchive(root *os.Root, staging string, header Header, session fs.FileInfo) (err error) {
	dir := cwdDirName(header.CWD)
	type part struct{ staged, dest string }
	var parts []part
	parents := []string{dir}
	for _, p := range []part{
		{archiveSubagentsDir, filepath.Join(dir, header.ID+subagentsDirSuffix)},
		{archiveDataDir, filepath.Join(dataDirName, header.ID)},
	} {
		if _, err := root.Lstat(filepath.Join(staging, p.staged)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("stat staged %s: %w", p.staged, err)
		}
		parts = append(parts, p)
		if parent := filepath.Dir(p.dest); !slices.Contains(parents, parent) {
			parents = append(parents, parent)
		}
	}
	if err := makeTargetDirs(root, parents); err != nil {
		return err
	}
	var placed []string
	defer func() {
		if err == nil {
			return
		}
		for _, p := range slices.Backward(placed) {
			if removeErr := root.RemoveAll(p); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove %s: %w", p, removeErr))
			}
		}
	}()
	sessionFile, err := s.linkStagedSession(root, staging, dir, header, session)
	if sessionFile != "" {
		placed = append(placed, sessionFile)
	}
	if err != nil {
		return err
	}
	if err := afterPlaced(archiveSessionName); err != nil {
		return err
	}
	for _, p := range parts {
		if err := root.Rename(filepath.Join(staging, p.staged), p.dest); err != nil {
			return fmt.Errorf("move %s into place: %w", p.staged, err)
		}
		placed = append(placed, p.dest)
		if err := afterPlaced(p.staged); err != nil {
			return err
		}
	}
	return nil
}

// makeTargetDirs creates the directories in root that placement moves files
// into. One that exists must be a directory: a symlink is refused, even one
// that leads inside the storage. Nothing is created unless all of them pass.
func makeTargetDirs(root *os.Root, names []string) error {
	var missing []string
	for _, name := range names {
		info, err := root.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, name)
		case err != nil:
			return fmt.Errorf("stat %s: %w", name, err)
		case !info.IsDir():
			return fmt.Errorf("%s in the session storage isn't a directory", name)
		}
	}
	for _, name := range missing {
		err := root.Mkdir(name, 0o700)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create %s: %w", name, err)
		}
		if info, err := root.Lstat(name); err != nil {
			return fmt.Errorf("stat %s: %w", name, err)
		} else if !info.IsDir() {
			return fmt.Errorf("%s in the session storage isn't a directory", name)
		}
	}
	return nil
}

// linkStagedSession links the staged session file into dir under the name
// Create would give it, and returns its path in root. On a filesystem
// without hard links it moves the file there instead, once it sees the
// name is free, and only when the file is still the regular file staged,
// whose info is staged, before and after the move. When that check fails
// after the move, the path is returned with the error, so that the caller
// removes what was moved.
func (s *Storage) linkStagedSession(root *os.Root, staging, dir string, header Header, staged fs.FileInfo) (string, error) {
	// A link, unlike a rename, never replaces a file that took the name
	// since uniqueFilename looked.
	src := filepath.Join(staging, archiveSessionName)
	for range 100 {
		filename, err := uniqueFilename(filepath.Join(s.baseDir, dir), sessionFilename(header))
		if err != nil {
			return "", fmt.Errorf("session filename: %w", err)
		}
		dest := filepath.Join(dir, filename)
		err = linkFile(root, src, dest)
		if noHardLinks(err) {
			// link(2) fails with EPERM for a directory too, so the staged
			// file may have been swapped for one.
			if err := checkStagedSession(root, src, staged); err != nil {
				return "", err
			}
			err = renameIfFree(root, src, dest)
			if err == nil {
				if err := checkStagedSession(root, dest, staged); err != nil {
					return dest, err
				}
			}
		}
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("move the session file into place: %w", err)
		}
		return dest, nil
	}
	return "", fmt.Errorf("no free file name for session %s in %s", header.ID, dir)
}

// checkStagedSession returns an error unless name in root is a regular file
// and the same file as staged.
func checkStagedSession(root *os.Root, name string, staged fs.FileInfo) error {
	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("stat %s: %w", name, err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, staged) {
		return fmt.Errorf("%s isn't the staged session file", name)
	}
	return nil
}

// noHardLinks reports whether err is a link failing because the filesystem
// has no hard links.
func noHardLinks(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)
}

// renameIfFree moves src to dest in root when nothing is at dest, and
// returns an error wrapping fs.ErrExist when something is. A file that takes
// dest between the look and the move is replaced.
func renameIfFree(root *os.Root, src, dest string) error {
	_, err := root.Lstat(dest)
	if err == nil {
		return fmt.Errorf("%s: %w", dest, fs.ErrExist)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", dest, err)
	}
	return root.Rename(src, dest)
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
