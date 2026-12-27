package importer

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
)

// textEntry holds the raw XML bytes for one LEGI text, collected from a single
// pass over the tarballs: its TEXTE_VERSION and the ARTICLE files co-located
// under its directory (keyed by LEGIARTI… id).
type textEntry struct {
	cid      string
	version  []byte            // texte/version/LEGITEXT….xml
	articles map[string][]byte // LEGIARTI… → ARTICLE xml
}

// tarIndex maps a text CID to its collected files.
type tarIndex struct {
	byCID map[string]*textEntry
}

// cids returns the indexed text CIDs in sorted order (stable iteration).
func (ti *tarIndex) cids() []string {
	out := make([]string, 0, len(ti.byCID))
	for c := range ti.byCID {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func (ti *tarIndex) entry(dir string) *textEntry {
	// Article paths name only the text directory, so files are grouped by it.
	te := ti.byCID[dir]
	if te == nil {
		te = &textEntry{articles: map[string][]byte{}}
		ti.byCID[dir] = te
	}
	return te
}

var (
	// A LEGITEXT… file living under texte/version or texte/struct.
	reVersion = regexp.MustCompile(`(?:^|/)texte/version/(LEGITEXT\d+)\.xml$`)
	reStruct  = regexp.MustCompile(`(?:^|/)texte/struct/(LEGITEXT\d+)\.xml$`)
	// An ARTICLE file under …/article/LEGI/ARTI/<shard>/LEGIARTI….xml.
	reArticle = regexp.MustCompile(`(?:^|/)article/.*?(LEGIARTI\d+)\.xml$`)
	// The directory that groups one text's files: JORFTEXT… for laws and
	// decrees, LEGITEXT… for codes.
	reTextDir = regexp.MustCompile(`((?:JORF|LEGI)TEXT\d+)/`)
)

// indexTar walks gzip-compressed tar streams and builds the CID→entry index.
// Later streams are updates: a file replaces the same file of an earlier one,
// which is how DILA's daily deltas apply to the global dump. keep selects files
// by path (nil = all). Files are grouped by text directory, and the index is
// then rekeyed to the LEGITEXT… CID found in each version/struct filename.
func indexTar(keep func(name string) bool, streams ...io.Reader) (*tarIndex, error) {
	byDir := &tarIndex{byCID: map[string]*textEntry{}}
	for _, r := range streams {
		if err := byDir.add(r, keep); err != nil {
			return nil, err
		}
	}

	// Rekey by LEGITEXT CID. Entries without a version or struct file have no
	// CID and cannot become an act: they are dropped.
	out := &tarIndex{byCID: map[string]*textEntry{}}
	for _, te := range byDir.byCID {
		if te.cid != "" && te.version != nil {
			out.byCID[te.cid] = te
		}
	}
	return out, nil
}

// add indexes one tarball by text directory, replacing files already seen.
func (ti *tarIndex) add(r io.Reader, keep func(name string) bool) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()

	// A delta lists the files DILA removed in liste_suppression_legi.dat. They
	// are dropped at the end, except those this same delta ships again.
	var removed []string
	added := map[string]bool{} // text directory + file id

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(hdr.Name)
		if path.Base(name) == "liste_suppression_legi.dat" {
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			removed = strings.Fields(string(b))
			continue
		}
		if !strings.HasSuffix(name, ".xml") || (keep != nil && !keep(name)) {
			continue
		}

		jm := reTextDir.FindStringSubmatch(name)
		if jm == nil {
			continue // not part of a text subtree
		}
		dir := jm[1]

		switch {
		case reVersion.MatchString(name):
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			te := ti.entry(dir)
			te.version = b
			added[dir+"/version"] = true
			te.cid = reVersion.FindStringSubmatch(name)[1]
		case reStruct.MatchString(name):
			te := ti.entry(dir)
			if te.cid == "" {
				te.cid = reStruct.FindStringSubmatch(name)[1]
			}
		case reArticle.MatchString(name):
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			te := ti.entry(dir)
			id := reArticle.FindStringSubmatch(name)[1]
			te.articles[id] = b
			added[dir+"/"+id] = true
		}
	}

	for _, name := range removed {
		name += ".xml" // listed without the extension
		dm := reTextDir.FindStringSubmatch(name)
		if dm == nil || ti.byCID[dm[1]] == nil {
			continue
		}
		te := ti.byCID[dm[1]]
		if m := reArticle.FindStringSubmatch(name); m != nil && !added[dm[1]+"/"+m[1]] {
			delete(te.articles, m[1])
		}
		if reVersion.MatchString(name) && !added[dm[1]+"/version"] {
			te.version = nil
		}
	}
	return nil
}
