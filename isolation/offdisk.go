package isolation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/text/unicode/norm"
)

// A .gitignore off the disk. git reads the .gitignore of a folder from the
// index when nothing is at its path on disk and the index holds that entry
// skip-worktree (dir.c, add_patterns and read_skip_worktree_file_from_index):
// a sparse checkout's patterns leave the file off the disk, and its rules
// still apply. That holds at every depth: above a folder inside a repo, at
// the folder itself, below it, and in a repo's top. The copy follows the
// same rule through one reader (indexReader, offDiskIgnores) and one use
// (offDisk.or):
//
//   - At Open, and again by each update that lands, the person's repo's
//     index is read with its objects lent read-only: listed unexpanded
//     (ls-files --sparse), its sparse folder entries' trees read by one
//     git cat-file --batch kept open, of which only the .gitignore entries
//     (and, for a folder inside a repo, the files under it) are kept. Each
//     skip-worktree .gitignore in a folder above the folder, at it or below
//     it, with nothing at its path on disk, is kept beside what the copy
//     keeps of the repo (saveEnclosing): the ones above in the frame's
//     folders, the rest in offdisk.json, by their folder's exact path from
//     the folder.
//   - Wherever a checkpoint or an update's theirs asks git about a folder
//     with nothing at its .gitignore's path, the one kept for that exact
//     path stands in. Anything at the path, the person's or a turn's, a
//     link or a folder too, wins, and reads as git reads it: git 2.37.1
//     and 2.39.5 read no rules from the index then (git 2.34.1 still read
//     them under a link; the newer is followed, checked 2026-12-23).
//   - A blob is read only where nothing is at the path. Where the folder is
//     on the person's disk, git needs it now: a blob, or a tree on the way
//     to it, the objects lack (a partial clone) refuses the copy and an
//     update (errIgnoreMissing), and git status in that folder fetches it
//     (checked on git 2.34.1 and 2.39.5, 2026-12-23). AgentBus never
//     fetches.
//   - The limit: where the folder is not on the person's disk (outside a
//     cone) and its blob or tree is missing, nothing is kept for it, and a
//     turn that makes the folder has its files counted as changes, as
//     before: a file too many can be seen and left out, lost work cannot.
//     A checkpoint is never refused for an ignore file never downloaded.
//   - A git older than 2.35 cannot read a sparse index unexpanded, and
//     expanded a missing tree passes for an empty one. At a repo's top
//     nothing is kept then; a folder inside a repo is refused, as its
//     tracked files would be left out (enclosedTracked).
//   - The index's path is compared to the folder's exactly, composed first
//     where the repo composes names (core.precomposeunicode), as git looks
//     a path up in its index: core.ignorecase folds the tracked list, not
//     this lookup. A kept file is found by its exact key, never through a
//     disk that may take case as one name.

// errIgnoreMissing: a .gitignore git reads from the index, or a tree on the
// way to it, is missing from the repo's objects, where git needs it now.
var errIgnoreMissing = errors.New("isolation: the git repository was only partly downloaded and part of it that says which files are ignored is missing; running git status in the folder fetches it")

// errOldSparse: a git older than 2.35 cannot read the sparse index whole.
var errOldSparse = errors.New("isolation: this git cannot read a sparse index")

// testOldGit, in tests, reads every index as a git older than 2.35 does,
// with no ls-files --sparse.
var testOldGit atomic.Bool

// indexEntry is one file of an index, a sparse folder entry expanded.
type indexEntry struct {
	path, object string
	skip         bool // skip-worktree: tagged S, or inside a sparse folder entry
}

// treeWant is what a read keeps of a sparse folder entry's tree.
type treeWant int

const (
	treeNone    treeWant = iota // not read
	treeIgnores                 // its .gitignore files; a missing tree keeps nothing under it
	treeAll                     // every file; a missing tree refuses (errIndex)
)

// indexReader reads the index in rules (a repo's rules kept in AgentBus's
// state, writeGitRules: no path of the person's is named to git), the
// repo's object folder objects lent read-only, through the scratch folder
// sd. git fetches nothing: the scratch folder names no promisor remote,
// and GIT_NO_LAZY_FETCH is set. Only exit codes and git's fixed formats
// are read.
type indexReader struct {
	ctx                       context.Context
	sd, rules, objects, empty string
	hash                      int // the object format's length in bytes
	cat                       *catFile
}

func newIndexReader(ctx context.Context, sd, rules, objects, format string) (*indexReader, error) {
	empty := filepath.Join(sd, "empty")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		return nil, err
	}
	hash := 20
	if format == "sha256" {
		hash = 32
	}
	return &indexReader{ctx: ctx, sd: sd, rules: rules, objects: objects, empty: empty, hash: hash}, nil
}

func (r *indexReader) close() {
	if r.cat != nil {
		r.cat.close()
	}
}

func (r *indexReader) command(args ...string) *exec.Cmd {
	cmd := privateGit(r.ctx, append([]string{"--git-dir=" + r.sd, "--work-tree=" + r.empty,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "core.excludesFile=/dev/null", "-c", "core.attributesFile=/dev/null"}, args...)...)
	cmd.Dir = r.empty
	cmd.Env = append(sealedGitEnv(), "GIT_INDEX_FILE="+filepath.Join(r.rules, "index"), "GIT_NO_LAZY_FETCH=1",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+quoteAlternate(r.objects))
	return cmd
}

// batch reads the objects oids by one git cat-file --batch kept open,
// all asked before the first answer is read, and hands each answer to each
// as it is read, in order: its type and content, or ok false when the
// objects lack it. The content is valid only during the call. An error
// each returns ends the batch and is returned as it is.
func (r *indexReader) batch(oids []string, each func(i int, a catAnswer) error) error {
	if r.cat == nil {
		c, err := startCatFile(r.command("cat-file", "--batch"))
		if err != nil {
			return gitOr(r.ctx, errIndex)
		}
		r.cat = c
	}
	var stop error
	err := r.cat.getAll(oids, func(i int, a catAnswer) error {
		stop = each(i, a)
		return stop
	})
	switch {
	case err == nil:
		return nil
	case stop != nil:
		return stop
	default:
		return gitOr(r.ctx, errIndex)
	}
}

// read lists the index. A sparse index (sparseIndexFile) is read unexpanded
// (ls-files --sparse, git 2.35), and the tree of each sparse folder entry
// is read as want says (treeIgnores, treeAll); onDisk says whether a
// folder is on the person's disk, where a missing tree under treeIgnores
// refuses (errIgnoreMissing). An older git cannot read a sparse index so:
// errOldSparse. Only the entries keep takes are kept.
//
// The sparse settings are handed to git only for a sparse index: from git
// 2.36 git makes a whole index sparse as it reads it under them, and the
// trees it computes for that freshen the lent objects, the person's
// (checked on git 2.39.5, 2026-12-23). Plain ls-files of a sparse index
// freshens them too (Fable's check, git 2.37.1), so a sparse folder entry is
// never expanded by git, only read by cat-file, which writes nothing.
func (r *indexReader) read(keep func(p string, skip bool) bool, want func(dir string) treeWant, onDisk func(dir string) bool) ([]indexEntry, error) {
	sparse, err := sparseIndexFile(filepath.Join(r.rules, "index"), r.hash)
	if err != nil {
		return nil, err
	}
	if sparse && (testOldGit.Load() || !(&Space{}).privateGitAtLeast(r.ctx, 2, 35)) {
		return nil, errOldSparse
	}
	// ls-files -s -t: "<tag> <mode> <object> <stage>\t<path>", S for
	// skip-worktree.
	var cmd *exec.Cmd
	if sparse {
		// git expands a sparse index as it reads it unless its own repo
		// keeps one: cone-mode sparse settings and a patterns file, even an
		// empty one (checked on git 2.37.1, 2026-12-13).
		if err := os.WriteFile(filepath.Join(r.sd, "info", "sparse-checkout"), nil, 0o600); err != nil {
			return nil, err
		}
		cmd = r.command("-c", "index.sparse=true", "-c", "core.sparseCheckout=true", "-c", "core.sparseCheckoutCone=true",
			"ls-files", "-z", "--sparse", "-s", "-t")
	} else {
		cmd = r.command("ls-files", "-z", "-s", "-t")
	}
	// Read as it comes, a record at a time: only what keep takes is held.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, gitOr(r.ctx, errIndex)
	}
	var entries []indexEntry
	var roots []treeToRead
	rd := bufio.NewReaderSize(stdout, 1<<16)
	for {
		rec, rerr := rd.ReadString(0)
		if rerr != nil && rerr != io.EOF {
			io.Copy(io.Discard, rd)
			cmd.Wait()
			return nil, gitOr(r.ctx, errIndex)
		}
		rec = strings.TrimSuffix(rec, "\x00")
		if meta, p, ok := strings.Cut(rec, "\t"); ok {
			f := strings.Fields(meta)
			if len(f) != 4 {
				io.Copy(io.Discard, rd)
				cmd.Wait()
				return nil, errIndex
			}
			if !sparse || f[1] != "040000" {
				if skip := f[0] == "S"; keep(p, skip) {
					entries = append(entries, indexEntry{path: p, object: f[2], skip: skip})
				}
			} else if dir := strings.TrimSuffix(p, "/"); want(dir) != treeNone {
				roots = append(roots, treeToRead{dir, f[2], want(dir)})
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		return nil, gitOr(r.ctx, errIndex)
	}
	return r.walk(entries, roots, keep, want, onDisk)
}

// treeToRead is a tree to read at dir, as w says.
type treeToRead struct {
	dir, oid string
	w        treeWant
}

// walk adds to entries the files under the trees roots that keep takes, all
// of them skip-worktree, reading the trees of every root one level at a
// time, each level by one batch of cat-file. Each tree is parsed as its
// answer is read, and only what keep takes and the trees of the next level
// are held. A tree below is followed only where want, asked of its folder,
// says to read it, under the mode its root was read in.
func (r *indexReader) walk(entries []indexEntry, roots []treeToRead, keep func(string, bool) bool, want func(string) treeWant, onDisk func(string) bool) ([]indexEntry, error) {
	level := roots
	for len(level) > 0 {
		oids := make([]string, len(level))
		for i, t := range level {
			oids[i] = t.oid
		}
		var next []treeToRead
		err := r.batch(oids, func(i int, a catAnswer) error {
			t := level[i]
			if !a.ok {
				switch {
				case t.w == treeAll:
					return errIndex
				case onDisk(t.dir):
					return errIgnoreMissing
				}
				return nil // not on disk: nothing kept under it
			}
			if a.typ != "tree" {
				return errIndex
			}
			// Entries of "<mode> <name>\0<object>", the object in binary.
			body := a.body
			for len(body) > 0 {
				sp := bytes.IndexByte(body, ' ')
				nul := bytes.IndexByte(body, 0)
				if sp < 0 || nul < sp || nul+1+r.hash > len(body) {
					return errIndex
				}
				mode, name := body[:sp], body[sp+1:nul]
				obj := body[nul+1 : nul+1+r.hash]
				body = body[nul+1+r.hash:]
				p := t.dir + "/" + string(name)
				if string(mode) == "40000" {
					if want(p) != treeNone {
						next = append(next, treeToRead{p, hex.EncodeToString(obj), t.w})
					}
				} else if keep(p, true) {
					entries = append(entries, indexEntry{path: p, object: hex.EncodeToString(obj), skip: true})
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		level = next
	}
	return entries, nil
}

// catFile is one git cat-file --batch, asked a batch of objects at a time:
// git answers each "<object> <type> <size>", the content and a newline, or
// "<object> missing", in the order asked.
type catFile struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	buf []byte // the last answer's content, reused for the next
}

// catAnswer is git's answer for one object.
type catAnswer struct {
	typ  string
	body []byte
	ok   bool
}

func startCatFile(cmd *exec.Cmd) (*catFile, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &catFile{cmd: cmd, in: in, out: bufio.NewReaderSize(out, 1<<16)}, nil
}

// getAll asks every one of oids, written while the answers are read, so
// neither pipe fills, and hands each answer to each as it is read. Its
// content is reused for the next answer, so each keeps a copy of what it
// holds on to.
func (c *catFile) getAll(oids []string, each func(i int, a catAnswer) error) error {
	written := make(chan error, 1)
	go func() {
		var b strings.Builder
		for _, oid := range oids {
			b.WriteString(oid)
			b.WriteByte('\n')
		}
		_, err := io.WriteString(c.in, b.String())
		written <- err
	}()
	for i, oid := range oids {
		a, err := c.answer(oid)
		if err == nil {
			err = each(i, a)
		}
		if err != nil {
			// Its answers are no longer read: a git left writing them would
			// never end, and close would wait for it.
			c.cmd.Process.Kill()
			c.in.Close() // the writer, if stuck, ends
			<-written
			return err
		}
	}
	return <-written
}

func (c *catFile) answer(oid string) (catAnswer, error) {
	head, err := c.out.ReadString('\n')
	if err != nil {
		return catAnswer{}, err
	}
	f := strings.Fields(head)
	if len(f) == 2 && f[0] == oid && f[1] == "missing" {
		return catAnswer{}, nil
	}
	if len(f) != 3 || f[0] != oid {
		return catAnswer{}, errIndex
	}
	n, err := strconv.Atoi(f[2])
	if err != nil || n < 0 {
		return catAnswer{}, errIndex
	}
	if cap(c.buf) < n+1 {
		c.buf = make([]byte, n+1)
	}
	b := c.buf[:n+1] // the content, then a newline
	if _, err := io.ReadFull(c.out, b); err != nil {
		return catAnswer{}, err
	}
	return catAnswer{typ: f[1], body: b[:n], ok: true}, nil
}

func (c *catFile) close() {
	c.in.Close()
	c.cmd.Wait()
}

// isIgnoreEntry is keep for a read that wants the skip-worktree .gitignore
// files only.
func isIgnoreEntry(p string, skip bool) bool { return skip && path.Base(p) == ".gitignore" }

// offDiskRead is what offDiskIgnores found: above, by the folder's path from
// the repo's top spelled as prefix ("" the top), the ones above the folder;
// own, by key (ignoreKey) of the path from the folder ("" the folder
// itself), the ones at it and below it.
type offDiskRead struct {
	above, own map[string][]byte
}

// offDiskIgnores is each .gitignore git reads from the index (entries, read
// by r) of the repo whose work tree's top is top, for the folder prefix
// ("" the top), with nothing at its path on disk: an entry held
// skip-worktree, in a folder above prefix, at it or below it, compared as
// git looks a path up in its index (sameIgnorePath). A blob is read only
// for those; one the objects lack refuses where its folder is on disk
// (errIgnoreMissing) and keeps nothing where it is not.
func offDiskIgnores(r *indexReader, entries []indexEntry, top, prefix string, cfg repoCfg) (offDiskRead, error) {
	var parts []string
	if prefix != "" {
		parts = strings.Split(prefix, "/")
	}
	out := offDiskRead{above: map[string][]byte{}, own: map[string][]byte{}}
	type want struct {
		above       bool
		key, object string
		onDisk      bool
	}
	var wants []want
	for _, en := range entries {
		if !isIgnoreEntry(en.path, en.skip) {
			continue
		}
		var d []string
		if dir := path.Dir(en.path); dir != "." {
			d = strings.Split(dir, "/")
		}
		k := min(len(d), len(parts))
		if !sameIgnorePath(d[:k], parts[:k], cfg) {
			continue
		}
		above, key, folder := false, "", ""
		if len(d) < len(parts) {
			above, key = true, strings.Join(parts[:len(d)], "/")
			folder = filepath.Join(top, filepath.FromSlash(key))
		} else {
			rest := strings.Join(d[len(parts):], "/")
			key = ignoreKey(rest, cfg.precompose)
			folder = filepath.Join(top, filepath.FromSlash(prefix), filepath.FromSlash(rest))
		}
		fi, err := os.Stat(folder)
		onDisk := err == nil && fi.IsDir()
		if onDisk {
			if _, err := os.Lstat(filepath.Join(folder, ".gitignore")); err == nil {
				continue // anything there: git reads the disk, never the index
			} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				return offDiskRead{}, errNotRead
			}
		}
		wants = append(wants, want{above, key, en.object, onDisk})
	}
	if len(wants) == 0 {
		return out, nil
	}
	oids := make([]string, len(wants))
	for i, w := range wants {
		oids[i] = w.object
	}
	err := r.batch(oids, func(i int, a catAnswer) error {
		w := wants[i]
		switch {
		case !a.ok && w.onDisk:
			return errIgnoreMissing
		case !a.ok:
			return nil // the limit: nothing kept (offdisk.go's header)
		case a.typ != "blob":
			return errIndex
		case w.above:
			out.above[w.key] = bytes.Clone(a.body)
		default:
			out.own[w.key] = bytes.Clone(a.body)
		}
		return nil
	})
	if err != nil {
		return offDiskRead{}, err
	}
	return out, nil
}

// sameIgnorePath says whether git takes the index's folder d as the folder
// p, as it looks a .gitignore up in its index: byte for byte, both composed
// first where the repo composes names.
func sameIgnorePath(d, p []string, cfg repoCfg) bool {
	for i := range d {
		if d[i] != p[i] && !(cfg.precompose && norm.NFC.String(d[i]) == norm.NFC.String(p[i])) {
			return false
		}
	}
	return true
}

// ignoreKey is the key a .gitignore's folder rel (from the folder; "" or "."
// the folder) is kept and looked up by: composed where the repo composes
// names.
func ignoreKey(rel string, nfc bool) string {
	if rel == "." {
		rel = ""
	}
	if nfc {
		rel = norm.NFC.String(rel)
	}
	return rel
}

// offDiskMeta is what keepOffDisk writes: each kept file's content by its
// folder's exact key, in one file, so no disk's way with names can join two
// keys or find one for another.
type offDiskMeta struct {
	NFC   bool              `json:"nfc"`
	Files map[string][]byte `json:"files"`
}

// keepOffDisk keeps r's own .gitignore files in dst/offdisk.json. Nothing
// when there are none.
func keepOffDisk(dst string, r offDiskRead, nfc bool) error {
	if len(r.own) == 0 {
		return nil
	}
	b, err := json.Marshal(offDiskMeta{NFC: nfc, Files: r.own})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dst, "offdisk.json"), b, 0o600)
}

// offDisk is the .gitignore files kept off a folder's disk (keepOffDisk).
type offDisk struct {
	nfc   bool
	files map[string][]byte
}

// testOffDiskReads, in tests, counts the calls of readOffDisk.
var testOffDiskReads atomic.Int64

// readOffDisk is what keepOffDisk kept at dst, or nil.
func readOffDisk(dst string) (*offDisk, error) {
	testOffDiskReads.Add(1)
	b, err := os.ReadFile(filepath.Join(dst, "offdisk.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errNotRead
	}
	var m offDiskMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, errNotRead
	}
	return &offDisk{nfc: m.NFC, files: m.Files}, nil
}

// kept is the file kept for the folder f (slash, from the folder's top; "."
// the top), found by its exact key only.
func (o *offDisk) kept(f string) ([]byte, bool) {
	b, ok := o.files[ignoreKey(f, o.nfc)]
	return b, ok
}

// or is copyOne as git reads a folder's .gitignore: whatever is at its
// path in the tree, which copyOne copies when it is a regular file and
// says when anything is there; else the file kept for that folder; else
// none.
func (o *offDisk) or(copyOne func(f, at string) (bool, error)) func(f, at string) error {
	return func(f, at string) error {
		present, err := copyOne(f, at)
		if err != nil || present || o == nil {
			return err
		}
		b, ok := o.kept(f)
		if !ok {
			return nil
		}
		if err := os.MkdirAll(at, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(at, ".gitignore"), b, 0o600)
	}
}

// sparseIndexFile says whether the index file at p is sparse: it holds the
// sdir extension (git's index-format.adoc), found past its entries, of
// version 2, 3 or 4, its objects hash bytes long. A file that does not
// read as an index is errIndex.
func sparseIndexFile(p string, hash int) (bool, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errIndex
	}
	if len(b) < 12+hash || string(b[:4]) != "DIRC" {
		return false, errIndex
	}
	version := binary.BigEndian.Uint32(b[4:8])
	n := binary.BigEndian.Uint32(b[8:12])
	if version < 2 || version > 4 {
		return false, errIndex
	}
	end := len(b) - hash
	off := 12
	for range n {
		// ctime, mtime, dev, ino, mode, uid, gid, size; the object; flags.
		start := off
		off += 40 + hash
		if off+2 > end {
			return false, errIndex
		}
		flags := binary.BigEndian.Uint16(b[off:])
		off += 2
		if version >= 3 && flags&0x4000 != 0 {
			off += 2
		}
		if version == 4 {
			// A varint of the bytes to strip from the last name, then the
			// rest of the name and a NUL.
			for {
				if off >= end {
					return false, errIndex
				}
				c := b[off]
				off++
				if c&0x80 == 0 {
					break
				}
			}
			nul := bytes.IndexByte(b[off:end], 0)
			if nul < 0 {
				return false, errIndex
			}
			off += nul + 1
			continue
		}
		nul := bytes.IndexByte(b[off:end], 0)
		if nul < 0 {
			return false, errIndex
		}
		// The name, then one to eight NULs to a multiple of eight.
		off = start + ((off - start + nul + 8) &^ 7)
		if off > end {
			return false, errIndex
		}
	}
	for off+8 <= end {
		size := int(binary.BigEndian.Uint32(b[off+4:]))
		if string(b[off:off+4]) == "sdir" {
			return true, nil
		}
		off += 8 + size
	}
	return false, nil
}
