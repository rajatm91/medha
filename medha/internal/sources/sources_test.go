package sources

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/rajatm91/medha/medha/internal/runstest"
)

var ladder = []runstest.S{{Load: 10, TTFT90: 0.5, TPOT90: 0.05, RPS: 10}, {Load: 20, TTFT90: 1, TPOT90: 0.08, RPS: 20}}

const mb = 1 << 20

// tree writes one run with two jobs under root/m/tiered/20261218 and returns root.
func tree(t *testing.T) string {
	root := t.TempDir()
	runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "20261218", Job: "gp-chat", Attempt: "t1", Stages: ladder, Sizing: "8 pods"})
	runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "20261218", Job: "gp-heavy-tail", Attempt: "t1", Stages: ladder[:1]})
	return root
}

type member struct {
	name string
	typ  byte
	body string
	link string
	pax  map[string]string
}

func archive(t *testing.T, ms ...member) *bytes.Buffer {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, m := range ms {
		if err := tw.WriteHeader(&tar.Header{Name: m.name, Typeflag: m.typ, Size: int64(len(m.body)), Mode: 0o644, Linkname: m.link, PAXRecords: m.pax}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(m.body))
	}
	tw.Close()
	gz.Close()
	return &buf
}

// tarOf packs a folder, per-request entries included as real files so the test can tell they were skipped.
func tarOf(t *testing.T, dir string) *bytes.Buffer {
	var ms []member
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			if d.Name() == "per_request_lifecycle_metrics.json" {
				ms = append(ms, member{name: filepath.ToSlash(rel), typ: tar.TypeReg, body: strings.Repeat("x", 4096)})
				return filepath.SkipDir
			}
			return nil
		}
		b, _ := os.ReadFile(p)
		ms = append(ms, member{name: filepath.ToSlash(rel), typ: tar.TypeReg, body: string(b)})
		return nil
	})
	return archive(t, ms...)
}

func shas(f *Found) []string {
	var out []string
	for _, a := range f.Attempts {
		out = append(out, a.Plan+"/"+a.RunDate+"/"+a.Job+"/"+a.Attempt+" "+a.SHA256+" "+a.Sizing)
	}
	sort.Strings(out)
	return out
}

func status(err error) int {
	var r *Refused
	if errors.As(err, &r) {
		return r.Status
	}
	return 0
}

func collect(where string, upload io.Reader, o Options) (*Found, error) {
	if o.MaxUnpacked == 0 {
		o.MaxUnpacked = 64 * mb
	}
	return Collect(context.Background(), where, upload, o)
}

type fakeGCS struct {
	root       string // objects are the files under root, named by their path below it
	downloaded []string
	grown      int64 // bytes every object gained after it was listed
}

func (g *fakeGCS) List(_ context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
	filepath.WalkDir(g.root, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(g.root, p)
		name := filepath.ToSlash(rel)
		if d.Name() == "per_request_lifecycle_metrics.json" { // a folder in the fixture, an 89 MB object in a real bucket
			if strings.HasPrefix(name, prefix) {
				out = append(out, Object{name, 89 * mb})
			}
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasPrefix(name, prefix) {
			st, _ := d.Info()
			out = append(out, Object{name, st.Size()})
		}
		return nil
	})
	return out, nil
}

func (g *fakeGCS) Download(_ context.Context, bucket, name, dest string, limit int64) error {
	g.downloaded = append(g.downloaded, name)
	b, err := os.ReadFile(filepath.Join(g.root, filepath.FromSlash(name)))
	if err != nil {
		return err
	}
	if int64(len(b))+g.grown > limit {
		return ErrTooBig
	}
	return os.WriteFile(dest, b, 0o644)
}

func TestSameRunByAllThreeInputs(t *testing.T) {
	root := tree(t)
	local, err := collect(root, nil, Options{Roots: []string{root}})
	if err != nil || len(local.Attempts) != 2 || local.Source != "local" {
		t.Fatalf("local: %+v %v", local, err)
	}
	if !strings.HasSuffix(shas(local)[0], " 8 pods") || !strings.HasPrefix(shas(local)[0], "tiered/20261218/gp-chat/t1 ") {
		t.Fatalf("names and sizing: %v", shas(local))
	}
	up, err := collect("", tarOf(t, root), Options{})
	if err != nil || up.Source != "upload" || strings.Join(shas(up), "|") != strings.Join(shas(local), "|") {
		t.Fatalf("upload: %v %v\nwant %v", shas(up), err, shas(local))
	}
	g := &fakeGCS{root: root}
	gcs, err := collect("gs://results/m/tiered/20261218/", nil, Options{Buckets: []string{"results"}, GCS: g})
	if err != nil || gcs.Source != "gcs" || strings.Join(shas(gcs), "|") != strings.Join(shas(local), "|") {
		t.Fatalf("gcs: %v %v\nwant %v", shas(gcs), err, shas(local))
	}
	for _, n := range g.downloaded {
		if strings.Contains(n, "per_request") {
			t.Fatalf("the per-request report was downloaded: %s", n)
		}
	}
	// A path at attempt level still knows its plan, run date and job, and still finds the sizing note above it.
	g = &fakeGCS{root: root}
	one, err := collect("gs://results/m/tiered/20261218/gp-chat/t1", nil, Options{Buckets: []string{"results"}, GCS: g})
	if err != nil || len(one.Attempts) != 1 || shas(one)[0] != shas(local)[0] {
		t.Fatalf("attempt level: %v %v", shas(one), err)
	}
	deep, err := collect(filepath.Join(root, "m", "tiered", "20261218", "gp-chat", "t1"), nil, Options{Roots: []string{root}})
	if err != nil || shas(deep)[0] != shas(local)[0] {
		t.Fatalf("local attempt level: %v %v", shas(deep), err)
	}
	// A local .tar.gz inside a root works like an upload.
	tgz := filepath.Join(root, "run.tar.gz")
	os.WriteFile(tgz, tarOf(t, filepath.Join(root, "m")).Bytes(), 0o644)
	if f, err := collect(tgz, nil, Options{Roots: []string{root}}); err != nil || strings.Join(shas(f), "|") != strings.Join(shas(local), "|") {
		t.Fatalf("local archive: %v", err)
	}
}

func TestLocalPathsAreHeldToTheRoots(t *testing.T) {
	root, outside := tree(t), tree(t)
	os.Symlink(outside, filepath.Join(root, "escape"))
	for name, c := range map[string]struct {
		path  string
		roots []string
		want  string
	}{
		"switched off":     {root, nil, "RUN_ROOTS"},
		"outside":          {outside, []string{root}, "RUN_ROOTS"},
		"dot-dot escape":   {filepath.Join(root, "..", filepath.Base(outside)), []string{root}, "RUN_ROOTS"},
		"symlink out":      {filepath.Join(root, "escape"), []string{root}, "RUN_ROOTS"},
		"symlink out deep": {filepath.Join(root, "escape", "m", "tiered"), []string{root}, "RUN_ROOTS"},
	} {
		_, err := collect(c.path, nil, Options{Roots: c.roots})
		if status(err) != 403 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a 403 naming %s", name, err, c.want)
		}
	}
	// /a/b-other is not inside /a/b.
	sibling := root + "-other"
	os.Rename(tree(t), sibling)
	t.Cleanup(func() { os.RemoveAll(sibling) })
	if _, err := collect(sibling, nil, Options{Roots: []string{root}}); status(err) != 403 {
		t.Errorf("a sibling whose name starts like the root: %v", err)
	}
	// A stage file that is a link to a file outside the root is not read.
	d := filepath.Join(root, "m", "tiered", "20261218", "gp-chat", "t1")
	os.Remove(filepath.Join(d, "stage_1_lifecycle_metrics.json"))
	os.Symlink(filepath.Join(outside, "m", "tiered", "20261218", "gp-chat", "t1", "stage_1_lifecycle_metrics.json"), filepath.Join(d, "stage_1_lifecycle_metrics.json"))
	f, err := collect(d, nil, Options{Roots: []string{root}})
	if err != nil || len(f.Attempts[0].Stages) != 1 || f.Attempts[0].Complete {
		t.Fatalf("a linked stage file must be left out: %+v %v", f, err)
	}
}

func TestHostileArchivesAreRefusedWhole(t *testing.T) {
	good := member{name: "tiered/d/gp-chat/t1/stage_0_lifecycle_metrics.json", typ: tar.TypeReg, body: "{}"}
	for name, bad := range map[string]member{
		"inner dot-dot": {name: "tiered/d/gp-chat/t1/x/../stage_1_lifecycle_metrics.json", typ: tar.TypeReg, body: "{}"},
		"twice":         {name: good.name, typ: tar.TypeReg, body: "{}"},
		"dot-dot":       {name: "tiered/../../../etc/stage_0_lifecycle_metrics.json", typ: tar.TypeReg, body: "{}"},
		"absolute":      {name: "/etc/cron.d/stage_0_lifecycle_metrics.json", typ: tar.TypeReg, body: "{}"},
		"symlink":       {name: "tiered/d/gp-chat/t1/config.yaml", typ: tar.TypeSymlink, link: "/etc/passwd"},
		"hardlink":      {name: "tiered/d/gp-chat/t1/config.yaml", typ: tar.TypeLink, link: "/etc/passwd"},
		"device":        {name: "tiered/d/gp-chat/t1/config.yaml", typ: tar.TypeChar},
	} {
		f, err := collect("", archive(t, good, bad), Options{})
		if status(err) != 400 || f != nil {
			t.Errorf("%s: %+v %v, want a 400 and nothing read", name, f, err)
		}
	}
	if _, err := collect("", strings.NewReader("not gzip"), Options{}); status(err) != 400 {
		t.Errorf("not an archive: %v", err)
	}
	big := member{name: "tiered/d/gp-chat/t1/stage_0_lifecycle_metrics.json", typ: tar.TypeReg, body: strings.Repeat(" ", 2*mb)}
	if _, err := collect("", archive(t, big), Options{MaxUnpacked: mb}); status(err) != 400 || !strings.Contains(err.Error(), "1 MB") {
		t.Errorf("over the cap: %v", err)
	}
	// Empty members cost something too: a small upload must not make folders without end.
	var many []member
	for i := 0; i < 4000; i++ {
		many = append(many, member{name: fmt.Sprintf("p/d/j/a%d/config.yaml", i), typ: tar.TypeReg})
	}
	if _, err := collect("", archive(t, many...), Options{MaxUnpacked: mb}); status(err) != 400 || !strings.Contains(err.Error(), "1 MB") {
		t.Errorf("thousands of empty members: %v", err)
	}
	// Folder entries cost something too, and one member must not make a long chain of folders.
	var dirs []member
	for i := 0; i < 4000; i++ {
		dirs = append(dirs, member{name: fmt.Sprintf("p/d%d/", i), typ: tar.TypeDir})
	}
	if _, err := collect("", archive(t, dirs...), Options{MaxUnpacked: mb}); status(err) != 400 || !strings.Contains(err.Error(), "1 MB") {
		t.Errorf("thousands of folder entries: %v", err)
	}
	deep := member{name: strings.Repeat("a/", 17) + "config.yaml", typ: tar.TypeReg, body: "{}"}
	if f, err := collect("", archive(t, good, deep), Options{}); status(err) != 400 || f != nil || !strings.Contains(err.Error(), "16 folders deep") {
		t.Errorf("a path 17 folders deep: %+v %v", f, err)
	}
	// Extended headers are inflated too and have no size of their own: 40 of 500 kB against a cap of 1 MB.
	var padded []member
	for i := 0; i < 40; i++ {
		padded = append(padded, member{name: fmt.Sprintf("p/skipped%d.txt", i), typ: tar.TypeReg, pax: map[string]string{"MEDHA.pad": strings.Repeat("x", 500<<10)}})
	}
	if _, err := collect("", archive(t, padded...), Options{MaxUnpacked: mb}); status(err) != 400 || !strings.Contains(err.Error(), "1 MB") {
		t.Errorf("large extended headers: %v", err)
	}
	// Many attempts, each with files under the file limit: what is kept in memory has a limit too, and it
	// counts the stage files, not only the config.
	var configs []member
	for i := 0; i < 72; i++ {
		configs = append(configs, member{name: fmt.Sprintf("p/d/j/a%d/config.yaml", i), typ: tar.TypeReg, body: "{}"},
			member{name: fmt.Sprintf("p/d/j/a%d/stage_0_lifecycle_metrics.json", i), typ: tar.TypeReg, body: `{"x":"` + strings.Repeat("a", 950<<10) + `"}`})
	}
	if f, err := collect("", archive(t, configs...), Options{MaxUnpacked: 128 * mb}); status(err) != 400 || f != nil || !strings.Contains(err.Error(), "64 MB together") {
		t.Errorf("many large attempts: %v", err)
	}
	// What is told about a bad file names the file, not where the server unpacked it.
	f, err := collect("", archive(t, member{name: "p/d/j/a/stage_0_lifecycle_metrics.json", typ: tar.TypeReg, body: "not json"}), Options{})
	if err != nil || len(f.Notes) != 1 || !strings.Contains(f.Notes[0], "stage_0_lifecycle_metrics.json") || strings.Contains(f.Notes[0], "medha-runs-") || strings.Contains(f.Notes[0], os.TempDir()) {
		t.Errorf("note: %v %v", f, err)
	}
	// The per-request report does not count against the cap: it is never written.
	huge := member{name: "tiered/d/gp-chat/t1/per_request_lifecycle_metrics.json", typ: tar.TypeReg, body: strings.Repeat("x", 2*mb)}
	if _, err := collect("", archive(t, huge), Options{MaxUnpacked: mb}); status(err) != 400 || !strings.Contains(err.Error(), "no stage_") {
		t.Errorf("an archive of only the per-request report holds no run: %v", err)
	}
}

func TestBucketsAndMissingNames(t *testing.T) {
	root := tree(t)
	g := &fakeGCS{root: root}
	for name, o := range map[string]Options{"switched off": {GCS: g}, "other bucket": {GCS: g, Buckets: []string{"elsewhere"}}} {
		if _, err := collect("gs://results/m/tiered", nil, o); status(err) != 403 || !strings.Contains(err.Error(), "RUN_BUCKETS") || len(g.downloaded) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := collect("gs://results/nothing/here", nil, Options{GCS: g, Buckets: []string{"results"}}); status(err) != 400 {
		t.Errorf("an empty prefix: %v", err)
	}
	// "…/tiered" must not also take "…/tiered-old".
	runstest.Make(t, root, runstest.Run{Plan: "tiered-old", RunDate: "20261101", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	f, err := collect("gs://results/m/tiered", nil, Options{GCS: g, Buckets: []string{"results"}})
	if err != nil || len(f.Attempts) != 2 {
		t.Fatalf("prefix must end at a folder: %d attempts, %v", len(f.Attempts), err)
	}

	// An archive in the bucket: read like an upload, and held to the cap before and while it is fetched.
	os.WriteFile(filepath.Join(root, "run.tar.gz"), tarOf(t, filepath.Join(root, "m")).Bytes(), 0o644)
	if f, err := collect("gs://results/run.tar.gz", nil, Options{GCS: g, Buckets: []string{"results"}}); err != nil || len(f.Attempts) != 3 || f.Source != "gcs" { // tiered-old is in the archive too
		t.Fatalf("archive in a bucket: %v %v", f, err)
	}
	if _, err := collect("gs://results/run.tar.gz", nil, Options{GCS: g, Buckets: []string{"results"}, MaxUnpacked: 512}); status(err) != 400 || !strings.Contains(err.Error(), "MB") {
		t.Errorf("an archive over the cap: %v", err)
	}
	if _, err := collect("gs://results/missing.tar.gz", nil, Options{GCS: g, Buckets: []string{"results"}}); status(err) != 400 {
		t.Errorf("an archive that is not there: %v", err)
	}
	os.Remove(filepath.Join(root, "run.tar.gz"))
	grew := &fakeGCS{root: root, grown: 64 * mb} // an object rewritten larger between the listing and the download
	if _, err := collect("gs://results/m/tiered/20261218", nil, Options{GCS: grew, Buckets: []string{"results"}}); status(err) != 400 {
		t.Errorf("an object that grew after it was listed: %v", err)
	}

	job := tarOf(t, filepath.Join(root, "m", "tiered", "20261218", "gp-chat")) // holds t1/… only: no plan, date or job
	if _, err := collect("", job, Options{}); status(err) != 400 || !strings.Contains(err.Error(), "plan, run_date, job") {
		t.Fatalf("missing names must be named: %v", err)
	}
	job = tarOf(t, filepath.Join(root, "m", "tiered", "20261218", "gp-chat"))
	f, err = collect("", job, Options{Fill: map[string]string{"plan": "epp", "run_date": "20261219", "job": "gp-chat"}})
	if err != nil || len(f.Attempts) != 1 || !strings.HasPrefix(shas(f)[0], "epp/20261219/gp-chat/t1 ") {
		t.Fatalf("filled names: %v %v", f, err)
	}
	if _, err := collect("", nil, Options{}); status(err) != 400 {
		t.Errorf("nothing given: %v", err)
	}
}
