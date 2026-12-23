// Package sources gets result folders from the three places a run can come from (an uploaded archive, a local
// path, a GCS path) and hands back the attempts found there.
package sources

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/rajatm91/medha/medha/internal/runs"
)

// Refused is an input the service will not read. Status is the HTTP status to answer with: 403 for a place that
// is not allowed, 400 for input that is wrong.
type Refused struct {
	Status int
	Msg    string
}

func (r *Refused) Error() string { return r.Msg }

func refuse(status int, format string, a ...any) error {
	return &Refused{status, fmt.Sprintf(format, a...)}
}

// Object is one GCS object.
type Object struct {
	Name string
	Size int64
}

// GCS is the little of Cloud Storage this package needs. Download fails with ErrTooBig when the object holds
// more than limit bytes.
type GCS interface {
	List(ctx context.Context, bucket, prefix string) ([]Object, error)
	Download(ctx context.Context, bucket, name, dest string, limit int64) error
}

// ErrTooBig is what Download returns for an object over its limit.
var ErrTooBig = errors.New("the object is larger than allowed")

// memberCost is charged against the cap for every archive member, so empty members are not free.
const memberCost = 512

// maxKept is the most that the result files and sizing notes of one path or archive may add up to. Six run dates
// of the full suite are under 2 MB.
const maxKept = 64 << 20

// inflated stops reading once an archive has inflated to more than left bytes. The member sizes in the headers
// do not cover everything that is inflated: extended headers carry up to 1 MB each and have no size of their own.
type inflated struct {
	r    io.Reader
	left int64
}

var errInflated = errors.New("inflated past the cap")

func (c *inflated) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errInflated
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// maxDepth is the most folders an archive path may have. A result tree is four deep; without a limit one member
// could make a chain of folders as long as the file system allows for the cost of one.
const maxDepth = 16

// Options are the operator's limits and the caller's extras.
type Options struct {
	Roots       []string          // folders a local path may lie in; empty switches local paths off
	Buckets     []string          // buckets a gs:// path may name; empty switches GCS paths off
	Fill        map[string]string // "plan", "run_date", "job" for input too shallow to hold them
	MaxUnpacked int64             // most bytes one archive or GCS path may put on disk
	GCS         GCS               // nil builds a real client on first use
}

// Found is what Collect read.
type Found struct {
	Attempts []*runs.Attempt
	Notes    []string // what was ignored, for the person adding the run
	Source   string   // "upload", "local" or "gcs"
	Location string   // the resolved path; empty for an upload
}

func isArchive(name string) bool {
	return strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz")
}

// Collect reads attempts from an upload (when upload is not nil) or from a local or gs:// path.
func Collect(ctx context.Context, where string, upload io.Reader, o Options) (*Found, error) {
	scratch, err := os.MkdirTemp("", "medha-runs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	switch {
	case upload != nil:
		if err := unpack(ctx, upload, scratch, o.MaxUnpacked); err != nil {
			return nil, err
		}
		return parse(scratch, scratch, scratch, "upload", "", o.Fill)
	case strings.HasPrefix(where, "gs://"):
		return fromGCS(ctx, where, scratch, o)
	case where == "":
		return nil, refuse(400, "give a file to upload or a path")
	}
	real, root, err := allowedLocal(where, o.Roots)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(real); err != nil {
		return nil, refuse(400, "cannot read %s", where)
	} else if !st.IsDir() {
		if !isArchive(real) {
			return nil, refuse(400, "%s is a file but not a .tar.gz", where)
		}
		f, err := os.Open(real)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if err := unpack(ctx, f, scratch, o.MaxUnpacked); err != nil {
			return nil, err
		}
		return parse(scratch, scratch, scratch, "local", real, o.Fill)
	}
	return parse(real, "", root, "local", real, o.Fill)
}

// allowedLocal resolves links and ".." in a path and returns it, with the allowed folder it lies in, only when it
// lies inside one.
// shortcut: the path is checked once and then read by name, so someone who can write inside a RUN_ROOTS folder on
// the server could swap a folder for a link in between; read through os.OpenRoot if such folders stop being trusted.
func allowedLocal(where string, roots []string) (string, string, error) {
	if len(roots) == 0 {
		return "", "", refuse(403, "local paths are switched off: the operator sets RUN_ROOTS to the folders that may be read")
	}
	abs, err := filepath.Abs(where)
	if err != nil {
		return "", "", refuse(400, "not a path: %s", where)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", "", refuse(400, "cannot read %s", where)
	}
	for _, root := range roots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(r, real); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return real, r, nil
		}
	}
	return "", "", refuse(403, "%s is outside the folders in RUN_ROOTS", where)
}

// parse finds and reads every attempt under root. Names come from the path below base, so a scratch folder's own
// location never leaks into them; an empty base uses the whole path. Nothing outside within is read.
func parse(root, base, within, source, location string, fill map[string]string) (*Found, error) {
	dirs, err := runs.FindAttempts(root)
	if err != nil {
		return nil, err
	}
	if len(dirs) == 0 {
		return nil, refuse(400, "no stage_<n>_lifecycle_metrics.json found: this is not an inference-perf result folder")
	}
	f, kept, sizing := &Found{Source: source, Location: location}, 0, map[string]string{}
	for _, d := range dirs {
		rel := d
		if base != "" {
			rel, _ = filepath.Rel(base, d)
		}
		names, err := runs.NamesFor(strings.Split(filepath.ToSlash(rel), "/"), fill)
		if err != nil {
			return nil, refuse(400, "%v", err)
		}
		a, err := runs.ParseAttempt(d, &names)
		if err != nil {
			f.Notes = append(f.Notes, fmt.Sprintf("ignored %s/%s/%s/%s: %v", names.Plan, names.RunDate, names.Job, names.Attempt, err))
			continue
		}
		run := filepath.Dir(filepath.Dir(d)) // the sizing note belongs to the run date: read once, one copy in memory
		note, seen := sizing[run]
		if !seen {
			note = runs.ReadSizing(d, within)
			sizing[run] = note
		}
		// Attempts are kept in memory until the runs are stored. The note counts for every attempt: it is
		// stored with each one.
		if kept += a.Bytes + len(note); kept > maxKept {
			return nil, refuse(400, "the result files hold more than %d MB together", maxKept>>20)
		}
		a.Sizing = note
		f.Attempts = append(f.Attempts, a)
	}
	return f, nil
}

// wanted reports whether a file of a result tree is read at all. Everything else, the per-request report
// included, is never written to disk.
func wanted(name string) bool {
	return runs.Wanted.MatchString(path.Base(name)) || strings.HasSuffix(name, runs.Sizing)
}

// unpack writes the wanted files of a .tar.gz under dest. A member that could write outside dest, or that is not
// a plain file or folder, fails the whole archive.
func unpack(ctx context.Context, r io.Reader, dest string, max int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return refuse(400, "not a .tar.gz archive")
	}
	tooBig := refuse(400, "the archive unpacks to more than %d MB", max>>20)
	// Members that are skipped are still inflated to get past them, so they have a budget too.
	// 17 times the cap: the files written, the skipped ones, and every header.
	tr, left, skipped := tar.NewReader(&inflated{r: gz, left: 17*max + 1<<20}), max, 16*max
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if errors.Is(err, errInflated) {
			return tooBig
		}
		if err != nil {
			return refuse(400, "the archive is damaged: %v", err)
		}
		name := filepath.ToSlash(h.Name)
		if left -= memberCost; left < 0 { // every entry, folders too: an archive of only folder entries is not free
			return tooBig
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg:
		default:
			return refuse(400, "the archive holds %s, which is a link or a device: only files and folders are accepted", h.Name)
		}
		if path.IsAbs(name) || strings.HasPrefix(name, "\\") || filepath.IsAbs(h.Name) || !filepath.IsLocal(filepath.FromSlash(name)) ||
			slices.Contains(strings.Split(name, "/"), "..") {
			return refuse(400, "the archive holds %s, a path that leaves the archive", h.Name)
		}
		if strings.Count(name, "/") > maxDepth {
			return refuse(400, "the archive holds a path more than %d folders deep", maxDepth)
		}
		if !wanted(name) {
			if skipped -= h.Size; skipped < 0 {
				return tooBig
			}
			continue
		}
		if left -= h.Size; left < 0 {
			return tooBig
		}
		out := filepath.Join(dest, filepath.FromSlash(name))
		twice := refuse(400, "the archive holds %s twice, or as both a file and a folder", h.Name)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return twice
		}
		f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return twice
		}
		_, err = io.CopyN(f, tr, h.Size)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if errors.Is(err, errInflated) {
			return tooBig
		}
		if err != nil {
			return refuse(400, "the archive is damaged: %v", err)
		}
	}
}

func fromGCS(ctx context.Context, where, scratch string, o Options) (*Found, error) {
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(where, "gs://"), "/")
	prefix = strings.Trim(prefix, "/")
	if len(o.Buckets) == 0 {
		return nil, refuse(403, "GCS paths are switched off: the operator sets RUN_BUCKETS to the buckets that may be read")
	}
	allowed := false
	for _, b := range o.Buckets {
		allowed = allowed || b == bucket
	}
	if !allowed {
		return nil, refuse(403, "the bucket %s is not in RUN_BUCKETS", bucket)
	}
	if !filepath.IsLocal(filepath.FromSlash(prefix)) && prefix != "" {
		return nil, refuse(400, "not a GCS path: %s", where)
	}
	g := o.GCS
	if g == nil {
		var err error
		if g, err = newGCS(ctx); err != nil {
			return nil, fmt.Errorf("cannot reach Cloud Storage: %w", err)
		}
	}
	tooBig := refuse(400, "%s holds more than %d MB of result files", where, o.MaxUnpacked>>20)
	fetch := func(name string, limit int64) error {
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return refuse(400, "the bucket holds an object named %s, which cannot be placed on disk safely", name)
		}
		dest := filepath.Join(scratch, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := g.Download(ctx, bucket, name, dest, limit); errors.Is(err, ErrTooBig) {
			return tooBig
		} else if err != nil {
			return fmt.Errorf("download gs://%s/%s: %w", bucket, name, err)
		}
		return nil
	}
	if isArchive(prefix) {
		listed, err := g.List(ctx, bucket, prefix)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", where, err)
		}
		if i := slices.IndexFunc(listed, func(ob Object) bool { return ob.Name == prefix }); i < 0 {
			return nil, refuse(400, "there is no %s", where)
		} else if listed[i].Size > o.MaxUnpacked {
			return nil, tooBig
		}
		if err := fetch(prefix, o.MaxUnpacked); err != nil {
			return nil, err
		}
		f, err := os.Open(filepath.Join(scratch, filepath.FromSlash(prefix)))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		tree := filepath.Join(scratch, ".unpacked")
		if err := unpack(ctx, f, tree, o.MaxUnpacked); err != nil {
			return nil, err
		}
		return parse(tree, tree, tree, "gcs", where, o.Fill)
	}
	list := prefix
	if list != "" {
		list += "/" // so "…/tiered" does not also match "…/tiered-old"
	}
	objects, err := g.List(ctx, bucket, list)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", where, err)
	}
	left, runDates := o.MaxUnpacked, map[string]bool{}
	for _, ob := range objects {
		if !wanted(ob.Name) {
			continue
		}
		if left -= ob.Size + memberCost; left < 0 {
			return nil, tooBig
		}
		if err := fetch(ob.Name, ob.Size); err != nil { // no more than was listed: an object can be rewritten in between
			return nil, err
		}
		if d := path.Dir(path.Dir(path.Dir(ob.Name))); !strings.HasSuffix(ob.Name, runs.Sizing) && d != "." {
			runDates[d] = true
		}
	}
	// The sizing note sits beside the jobs, so a path given at job or attempt level does not list it.
	var dates []string
	for d := range runDates {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	for _, d := range dates {
		name := d + "/" + runs.Sizing
		if _, err := os.Stat(filepath.Join(scratch, filepath.FromSlash(name))); err == nil {
			continue
		}
		if found, err := g.List(ctx, bucket, name); err == nil && len(found) == 1 && found[0].Name == name {
			if err := fetch(name, 1<<20); err != nil {
				return nil, err
			}
		}
	}
	found, err := parse(scratch, scratch, scratch, "gcs", where, o.Fill)
	var r *Refused
	if errors.As(err, &r) && strings.HasPrefix(r.Msg, "no stage_") {
		return nil, refuse(400, "no stage_<n>_lifecycle_metrics.json under %s: check the path", where)
	}
	return found, err
}
