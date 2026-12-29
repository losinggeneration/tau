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
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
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
)

// Limits of an archive ImportArchive accepts. They are variables so that
// tests can lower them.
var (
	maxArchiveEntries       = 20000
	maxArchiveBytes   int64 = 4 << 30
)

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
func (s *Storage) ExportArchive(ctx context.Context, id, cwd string, w io.Writer) (written int64, err error) {
	if err := checkArchiveCWD(cwd); err != nil {
		return 0, err
	}
	sessionPath, err := s.findExactID(id)
	if err != nil {
		return 0, err
	}
	header, err := ReadHeader(sessionPath)
	if err != nil {
		return 0, fmt.Errorf("read session %s: %w", id, err)
	}
	if !s.belongsTo(sessionPath, header, cwd) {
		return 0, fmt.Errorf("session %s: %w", id, ErrOtherProject)
	}
	tw := tar.NewWriter(w)
	written, err = addArchiveFile(ctx, tw, sessionPath, archiveSessionName)
	if err != nil {
		return written, err
	}
	for _, tree := range []struct{ dir, prefix string }{
		{filepath.Join(filepath.Dir(sessionPath), id+subagentsDirSuffix), archiveSubagentsDir},
		{filepath.Join(s.baseDir, dataDirName, id), archiveDataDir},
	} {
		n, err := addArchiveTree(ctx, tw, tree.dir, tree.prefix)
		written += n
		if err != nil {
			return written, err
		}
	}
	if err := tw.Close(); err != nil {
		return written, fmt.Errorf("finish the session archive: %w", err)
	}
	return written, nil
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

// addArchiveTree adds every regular file under dir, which may be missing,
// as prefix/<path relative to dir>.
func addArchiveTree(ctx context.Context, tw *tar.Writer, dir, prefix string) (int64, error) {
	var written int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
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
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return fmt.Errorf("name %s in the session archive: %w", p, err)
		}
		n, err := addArchiveFile(ctx, tw, p, prefix+"/"+filepath.ToSlash(rel))
		written += n
		return err
	})
	return written, err
}

// addArchiveFile adds the file at name as entry. The size is fixed when the
// file is opened, cut back to the last complete line for a JSONL file.
func addArchiveFile(ctx context.Context, tw *tar.Writer, name, entry string) (n int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// O_NONBLOCK keeps a FIFO swapped in after the walk from blocking the open.
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	size := info.Size()
	if strings.HasSuffix(entry, ".jsonl") {
		if size, err = completeLinesSize(f, size); err != nil {
			return 0, fmt.Errorf("read %s: %w", name, err)
		}
	}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: entry, Size: size, Mode: 0o600, ModTime: info.ModTime()}
	if err := tw.WriteHeader(hdr); err != nil {
		return 0, fmt.Errorf("add %s to the session archive: %w", entry, err)
	}
	n, err = io.Copy(tw, io.NewSectionReader(f, 0, size))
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
// and moved into place only once the whole archive was read.
func (s *Storage) ImportArchive(ctx context.Context, cwd, parentNode string, r io.Reader) (_ Imported, err error) {
	if err := checkArchiveCWD(cwd); err != nil {
		return Imported{}, err
	}
	staging, err := os.MkdirTemp(s.baseDir, incomingDirPrefix+"*")
	if err != nil {
		return Imported{}, fmt.Errorf("create a staging directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(staging); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove the staging directory: %w", removeErr))
		}
	}()
	header, total, err := stageArchive(ctx, staging, cwd, parentNode, r)
	if err != nil {
		return Imported{}, err
	}
	if err := s.placeArchive(staging, header); err != nil {
		return Imported{}, err
	}
	s.invalidateIndex()
	return Imported{ID: header.ID, Bytes: total}, nil
}

// stageArchive writes the archive's files into staging and returns the new
// session's header and the archive's content bytes.
func stageArchive(ctx context.Context, staging, cwd, parentNode string, r io.Reader) (header Header, total int64, err error) {
	root, err := os.OpenRoot(staging)
	if err != nil {
		return Header{}, 0, fmt.Errorf("open the staging directory: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the staging directory: %w", closeErr))
		}
	}()
	counted := &countingReader{r: r}
	tr := tar.NewReader(counted)
	seen := make(map[string]bool)
	for entries := 0; ; entries++ {
		if err := ctx.Err(); err != nil {
			return Header{}, 0, err
		}
		start := counted.n
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if entries == 0 {
				return Header{}, 0, errors.New("the session archive is empty")
			}
			// A stream cut off between entries reads as a clean end without
			// the two zero blocks of the end marker.
			if counted.n-start < 2*tarBlockSize {
				return Header{}, 0, errors.New("the session archive ends early")
			}
			break
		}
		// An insecure name comes with its header, and checkArchiveEntry
		// refuses it.
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return Header{}, 0, fmt.Errorf("read the session archive: %w", err)
		}
		if entries >= maxArchiveEntries {
			return Header{}, 0, fmt.Errorf("the session archive has more than %d entries", maxArchiveEntries)
		}
		if err := checkArchiveEntry(hdr, seen); err != nil {
			return Header{}, 0, err
		}
		switch {
		case entries == 0 && hdr.Name != archiveSessionName:
			return Header{}, 0, fmt.Errorf("the session archive starts with %q, not %s", hdr.Name, archiveSessionName)
		case entries > 0 && !archivePart(hdr.Name):
			return Header{}, 0, fmt.Errorf("the session archive has an unexpected entry %q", hdr.Name)
		}
		if hdr.Size > maxArchiveBytes-total {
			return Header{}, 0, fmt.Errorf("the session archive holds more than %d bytes", maxArchiveBytes)
		}
		total += hdr.Size
		if entries == 0 {
			if header, err = stageSession(root, tr, cwd, parentNode); err != nil {
				return Header{}, 0, err
			}
			continue
		}
		if err := writeStaged(root, hdr.Name, tr); err != nil {
			return Header{}, 0, err
		}
	}
	if err := checkArchivePadding(counted); err != nil {
		return Header{}, 0, err
	}
	return header, total, nil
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
// the archived one, and returns the new header.
func stageSession(root *os.Root, r io.Reader, cwd, parentNode string) (Header, error) {
	br := bufio.NewReader(r)
	line, err := readArchiveHeaderLine(br)
	if err != nil {
		return Header{}, err
	}
	source, err := ParseHeader(line)
	if err != nil {
		return Header{}, fmt.Errorf("the archived session: %w", err)
	}
	if source.ID == "" {
		return Header{}, errors.New("the archived session's header has no ID")
	}
	if source.Version < 0 || source.Version > CurrentSessionVersion {
		return Header{}, fmt.Errorf("the archived session has format version %d; this build reads up to %d", source.Version, CurrentSessionVersion)
	}
	parent := source.ID
	header := NewHeader(cwd, &parent, nil, source.Name)
	header.Version = source.Version
	header.ParentNode = parentNode
	encoded, err := MarshalEntry(header)
	if err != nil {
		return Header{}, err
	}
	content := io.MultiReader(bytes.NewReader(append(encoded, '\n')), br)
	if err := writeStaged(root, archiveSessionName, content); err != nil {
		return Header{}, err
	}
	return header, nil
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
// content.
func writeStaged(root *os.Root, name string, r io.Reader) (err error) {
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(filepath.FromSlash(dir), 0o700); err != nil {
			return fmt.Errorf("stage %s: %w", name, err)
		}
	}
	f, err := root.OpenFile(filepath.FromSlash(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("stage %s: %w", name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close staged %s: %w", name, closeErr))
		}
	}()
	if _, err := io.Copy(f, r); err != nil {
		return fmt.Errorf("stage %s: %w", name, err)
	}
	return nil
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

// placeArchive moves the staged subagent and data directories, then the
// session file, into place. On failure it removes what it moved.
func (s *Storage) placeArchive(staging string, header Header) (err error) {
	dir := s.DirForCWD(header.CWD)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create session dir: %w", err)
	}
	var placed []string
	defer func() {
		if err == nil {
			return
		}
		for _, p := range placed {
			if removeErr := os.RemoveAll(p); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("remove %s: %w", p, removeErr))
			}
		}
	}()
	for _, part := range []struct{ staged, dest string }{
		{archiveSubagentsDir, filepath.Join(dir, header.ID+subagentsDirSuffix)},
		{archiveDataDir, filepath.Join(s.baseDir, dataDirName, header.ID)},
	} {
		src := filepath.Join(staging, part.staged)
		if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("stat staged %s: %w", part.staged, err)
		}
		if err := os.MkdirAll(filepath.Dir(part.dest), 0o700); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(part.dest), err)
		}
		if err := os.Rename(src, part.dest); err != nil {
			return fmt.Errorf("move %s into place: %w", part.staged, err)
		}
		placed = append(placed, part.dest)
	}
	// A link, unlike a rename, never replaces a file that took the name
	// since uniqueFilename looked.
	src := filepath.Join(staging, archiveSessionName)
	for range 100 {
		filename, err := uniqueFilename(dir, sessionFilename(header))
		if err != nil {
			return fmt.Errorf("session filename: %w", err)
		}
		err = os.Link(src, filepath.Join(dir, filename))
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("move the session file into place: %w", err)
		}
		return nil
	}
	return fmt.Errorf("no free file name for session %s in %s", header.ID, dir)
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
