package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// viewState is what a merged view of a chain (MergeChain, MergeView) knows of
// itself and its entries beyond what its JSON keeps (MarshalViewState,
// #2704): the fields of Manifest, FileEntry and ChunkEntry that aren't
// serialized, which the merge and the read that loaded each version set.
// Each entry is named by its index, and by its path and key, or its key, so
// a state is never read onto another manifest.
//
// FileEntry.unordered isn't kept: placeFiles sets it on the entry it places,
// never on Files. Nor are UnstoredFiles: a merge reads them as entries with
// no S3Key (withUnstored), which no key, and no depth, is read for.
type viewState struct {
	Version int          `json:"version"`
	Files   []fileState  `json:"files,omitempty"`
	Chunks  []chunkState `json:"chunks,omitempty"`
	// Chain is the versions of the view's chain (Manifest.chain), kept when
	// an entry is recorded in another prefix or bucket than the view's: the
	// only ones FromViewJSON takes an entry's to be (#3168).
	Chain []chainState `json:"chain,omitempty"`
}

// chainState is what viewState keeps of a version of the view's chain.
type chainState struct {
	UploadID string `json:"upload_id"`
	Prefix   string `json:"prefix"`
	Bucket   string `json:"bucket"`
}

// viewStateVersion is the version of what MarshalViewState encodes: 3 since
// #3168 removed the keys of files a release before v0.58.0 stored, at the
// prefix as path.Join cleaned it, at a full key, as a duplicate of another
// file of its upload, or at a compacted version's merged roots, and whether
// a view is merged or its version compacted, which only took a key that
// names no upload for the manifest's own (EntryOwners): a state keeps none
// of them. unmarshalViewState refuses a state of another
// version, so the cache's entry isn't trusted and the view is read from S3
// again, one of a later version too (#2848): it was refused as one that
// needs a newer cargoship (ErrNeedsNewerCargoship), which the cache took for
// an entry this build can't read, though a state is the cache's and no
// format of the manifest's, so after a downgrade a write-only writer's
// every cycle failed.
const viewStateVersion = 3

// fileState is what viewState keeps of the FileEntry at Index of Files.
type fileState struct {
	Index      int            `json:"index"`
	Path       string         `json:"path"`
	S3Key      string         `json:"s3_key"`
	ChainDepth int            `json:"chain_depth,omitempty"`
	RecordedIn *recordedState `json:"recorded_in,omitempty"`
}

// chunkState is what viewState keeps of the ChunkEntry at Index of Chunks.
type chunkState struct {
	Index      int            `json:"index"`
	S3Key      string         `json:"s3_key"`
	RecordedIn *recordedState `json:"recorded_in,omitempty"`
}

// recordedState is an entryPrefix that is set.
type recordedState struct {
	Prefix string `json:"prefix"`
	Bucket string `json:"bucket"`
}

func recordedOf(p entryPrefix) *recordedState {
	if !p.set {
		return nil
	}
	return &recordedState{Prefix: p.prefix, Bucket: p.bucket}
}

func (r *recordedState) entryPrefix() entryPrefix {
	if r == nil {
		return entryPrefix{}
	}
	return entryPrefix{prefix: r.Prefix, bucket: r.Bucket, set: true}
}

// MarshalViewState encodes what m, as a merged view of a chain (MergeChain,
// MergeView), knows of itself and its entries beyond what its JSON keeps:
// the prefix and bucket of the version that recorded each entry, and its
// depth in the chain (#2704). A view read back from its JSON alone, as a
// fleet writer's manifest cache read it, resolved its keys by the newest
// version's prefix, so the writer took a file another version recorded for
// lost and uploaded a full version.
//
// It returns nil where m knows nothing beyond its JSON, as a version read
// on its own. unmarshalViewState sets what it encodes on the manifest m's
// JSON decodes to.
func MarshalViewState(m *Manifest) (json.RawMessage, error) {
	if m == nil {
		return nil, errors.New("manifest: view state: nil manifest")
	}
	s := viewState{Version: viewStateVersion}
	for i := range m.Files {
		f := &m.Files[i]
		fs := fileState{Index: i, Path: f.Path, S3Key: f.S3Key, ChainDepth: f.chainDepth, RecordedIn: recordedOf(f.recordedIn)}
		if fs.ChainDepth != 0 || fs.RecordedIn != nil {
			s.Files = append(s.Files, fs)
		}
	}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		cs := chunkState{Index: i, S3Key: c.S3Key, RecordedIn: recordedOf(c.recordedIn)}
		if cs.RecordedIn != nil {
			s.Chunks = append(s.Chunks, cs)
		}
	}
	if len(s.Files) == 0 && len(s.Chunks) == 0 {
		return nil, nil
	}
	recorded := func(r *recordedState) bool { return r != nil }
	if slices.ContainsFunc(s.Files, func(f fileState) bool { return recorded(f.RecordedIn) }) ||
		slices.ContainsFunc(s.Chunks, func(c chunkState) bool { return recorded(c.RecordedIn) }) {
		for _, v := range m.chain {
			s.Chain = append(s.Chain, chainState{UploadID: v.id, Prefix: v.prefix, Bucket: v.bucket})
		}
	}
	data, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("manifest: marshal view state: %w", err)
	}
	return data, nil
}

// unmarshalViewState sets on m, as decoded from the JSON of a view, what
// data, as MarshalViewState encoded it of that view, records (#2704). Empty
// data records nothing. It refuses data that doesn't describe m, and then
// sets nothing: an entry it names that m doesn't hold at that index, with
// that path and key, entries out of order, or a negative depth.
func unmarshalViewState(m *Manifest, data []byte) error {
	if m == nil {
		return errors.New("manifest: view state: nil manifest")
	}
	if len(data) == 0 {
		return nil
	}
	var s viewState
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("manifest: view state: %w", err)
	}
	switch {
	case s.Version > viewStateVersion: // #2848: no ErrNeedsNewerCargoship, as the manifest this build reads
		return fmt.Errorf("manifest: view state: version %d, of a build after this one's %d: read the view "+
			"from its versions again", s.Version, viewStateVersion)
	case s.Version < viewStateVersion:
		return fmt.Errorf("manifest: view state: version %d, of a build before this one's %d: read the view "+
			"from its versions again", s.Version, viewStateVersion)
	}
	prev := -1
	for _, fs := range s.Files {
		switch {
		case fs.Index <= prev || fs.Index >= len(m.Files):
			return fmt.Errorf("manifest: view state: file %d: no such entry, or out of order", fs.Index)
		case m.Files[fs.Index].Path != fs.Path || m.Files[fs.Index].S3Key != fs.S3Key:
			return fmt.Errorf("manifest: view state: file %d: the manifest's entry is %q at %q, not %q at %q", fs.Index,
				m.Files[fs.Index].Path, m.Files[fs.Index].S3Key, fs.Path, fs.S3Key)
		case fs.ChainDepth < 0:
			return fmt.Errorf("manifest: view state: file %d: chain depth %d", fs.Index, fs.ChainDepth)
		}
		prev = fs.Index
	}
	prev = -1
	for _, cs := range s.Chunks {
		switch {
		case cs.Index <= prev || cs.Index >= len(m.Chunks):
			return fmt.Errorf("manifest: view state: chunk %d: no such entry, or out of order", cs.Index)
		case m.Chunks[cs.Index].S3Key != cs.S3Key:
			return fmt.Errorf("manifest: view state: chunk %d: the manifest's entry is at %q, not %q", cs.Index,
				m.Chunks[cs.Index].S3Key, cs.S3Key)
		}
		prev = cs.Index
	}
	if err := checkStateChain(m, s); err != nil {
		return err
	}
	for _, fs := range s.Files {
		f := &m.Files[fs.Index]
		f.chainDepth = fs.ChainDepth
		f.recordedIn = fs.RecordedIn.entryPrefix()
	}
	for _, cs := range s.Chunks {
		c := &m.Chunks[cs.Index]
		c.recordedIn = cs.RecordedIn.entryPrefix()
	}
	m.chain = nil
	for _, v := range s.Chain {
		m.chain = append(m.chain, viewVersion{id: v.UploadID, prefix: v.Prefix, bucket: v.Bucket})
	}
	return nil
}

// checkStateChain refuses s, a state of m, when the prefix an entry of it
// is recorded in isn't the prefix, in its bucket, of a version of the
// view's chain as s lists it (#3168), or when that chain isn't one: its
// newest isn't m's own upload, prefix and bucket, or a version of it has no
// upload ID (ValidUploadID), or a prefix that isn't its canonical spelling.
// The key of such an entry is checked under the prefix it is recorded in
// (checkRecordedKeys), so a state edited to name another, or a cache entry
// gone bad, can't have a key taken under a prefix no version of the view
// records.
func checkStateChain(m *Manifest, s viewState) error {
	chain := map[recordedState]bool{}
	for i, v := range s.Chain {
		switch c, _ := CanonicalPrefix(v.Prefix); {
		case i == 0 && (v.UploadID != m.UploadID || v.Prefix != m.Prefix || v.Bucket != m.Bucket):
			return fmt.Errorf("manifest: view state: chain[0] is upload %q at s3://%s/%s, not the view's own, %q at "+
				"s3://%s/%s", v.UploadID, v.Bucket, v.Prefix, m.UploadID, m.Bucket, m.Prefix)
		case !ValidUploadID(v.UploadID):
			return fmt.Errorf("manifest: view state: chain[%d]: upload ID %q isn't one", i, v.UploadID)
		case v.Prefix != c:
			return fmt.Errorf("manifest: view state: chain[%d]: prefix %q isn't its canonical spelling %q", i, v.Prefix, c)
		}
		chain[recordedState{Prefix: v.Prefix, Bucket: v.Bucket}] = true
	}
	in := func(what string, i int, r *recordedState) error {
		if r == nil || chain[*r] {
			return nil
		}
		return fmt.Errorf("manifest: view state: %s %d: recorded in s3://%s/%s, which no version of the view's chain "+
			"records", what, i, r.Bucket, r.Prefix)
	}
	for _, fs := range s.Files {
		if err := in("file", fs.Index, fs.RecordedIn); err != nil {
			return err
		}
	}
	for _, cs := range s.Chunks {
		if err := in("chunk", cs.Index, cs.RecordedIn); err != nil {
			return err
		}
	}
	return nil
}
