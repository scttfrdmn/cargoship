package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// viewState is what a merged view of a chain (MergeChain, MergeView) knows of
// itself and its entries beyond what its JSON keeps (MarshalViewState,
// #2704): the fields of Manifest, FileEntry and ChunkEntry that aren't
// serialized, which the merge and the read that loaded each version set.
// Each entry is named by its index, and by its path and key, or its key, so
// a state is never read onto another manifest.
//
// The #2704 review, 1 and 2: never a listing's verdict, ancestorKey or
// ancestorErr, which markCompactedAncestors sets on a compacted version's
// files of the uploads a prune merged into it. Kept, a listing that failed
// once refused the file at every read back, a dataset stored at the cleaned
// prefix since was never seen, and the reason came back as text. The state
// keeps which files those are (ancestorOf), and MarkCachedView judges them
// again.
//
// The #2704 review, round 2, 3: nor readUnrooted, the verdict of HeldRooted's
// listing that nothing of a manifest recording "/p" is under
// /p/uploads/<id>/, so its keys are read under p, as a moved upload's are.
// Kept, every read back took the view for moved, and no cycle listed there
// again, so objects stored there since, by a resume of an upload before
// #2132, were missed. Read back, the view is read held rooted, with the
// other spelling of each key as the alternate, as v0.54.0 read it back, and
// a cycle judges it again (refuseRootedChain, HeldRootedAt).
//
// FileEntry.unordered isn't kept: placeFiles sets it on the entry it places,
// never on Files. Nor are UnstoredFiles: a merge reads them as entries with
// no S3Key (withUnstored), which no key, and no depth, is read for.
type viewState struct {
	Version   int          `json:"version"`
	Merged    bool         `json:"merged,omitempty"`
	Compacted bool         `json:"compacted,omitempty"`
	Files     []fileState  `json:"files,omitempty"`
	Chunks    []chunkState `json:"chunks,omitempty"`
}

// viewStateVersion is the version of what MarshalViewState encodes: 2 since
// it keeps a duplicate's binding (FileEntry.dupKey, the #2775 review, round
// 3). A state of #2704's, which has no version, kept none, and nothing
// works it out again, so a view read back from it read #2745's duplicate
// under the prefix as typed, where nothing is stored, for as long as a
// fleet writer kept merging its cycles over it. UnmarshalViewState refuses
// a state of another version (round 4), so the cache's entry isn't trusted
// and the view is read from S3 again, one of a later version too (#2848):
// it was refused as one that needs a newer cargoship
// (ErrNeedsNewerCargoship), which the cache took for an entry this build
// can't read, though a state is the cache's and no format of the
// manifest's, so after a downgrade a write-only writer's every cycle
// failed. Round 5: a binding
// carries the upload and format of the version that recorded it (dup_of),
// and one without is refused, so a state of a build before that, which no
// release wrote, is read from S3 again too. 3 since #2798: a state keeps
// which entries are read by their own path in their upload's root under
// the prefix cleaned (cleaned_key), and the read back sets it as it is, so
// one saved before cleanedFileKey held such a key to its format's layout,
// which no release wrote either, would read an entry there that the view
// built from S3 reads as typed.
const viewStateVersion = 3

// fileState is what viewState keeps of the FileEntry at Index of Files.
type fileState struct {
	Index      int            `json:"index"`
	Path       string         `json:"path"`
	S3Key      string         `json:"s3_key"`
	ChainDepth int            `json:"chain_depth,omitempty"`
	FullKey    bool           `json:"full_key,omitempty"`
	CleanedKey bool           `json:"cleaned_key,omitempty"`
	DupKey     bool           `json:"dup_key,omitempty"` // #2775 review, round 3
	DupOf      *dupState      `json:"dup_of,omitempty"`  // round 5
	RecordedIn *recordedState `json:"recorded_in,omitempty"`
	AncestorOf *ancestorState `json:"ancestor_of,omitempty"`
}

// dupState is the dupRecord of an entry whose DupKey is set: the upload and
// format of the version that recorded it.
type dupState struct {
	UploadID string `json:"upload_id"`
	Format   string `json:"format"`
}

// dupStateOf is f's dupState, nil when f isn't read as a duplicate in its
// upload's root.
func dupStateOf(f *FileEntry) *dupState {
	if !f.dupKey {
		return nil
	}
	return &dupState{UploadID: f.dupOf.uploadID, Format: f.dupOf.format}
}

func (d *dupState) record() dupRecord {
	if d == nil {
		return dupRecord{}
	}
	return dupRecord{uploadID: d.UploadID, format: d.Format}
}

// ancestorState is an ancestorRoot that is set.
type ancestorState struct {
	Version string `json:"version"`
	Root    string `json:"root"`
}

// chunkState is what viewState keeps of the ChunkEntry at Index of Chunks.
type chunkState struct {
	Index         int            `json:"index"`
	S3Key         string         `json:"s3_key"`
	WriterVersion string         `json:"writer_version,omitempty"`
	RecordedIn    *recordedState `json:"recorded_in,omitempty"`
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

// StatelessDuplicate reports whether m, a view read back from its JSON with
// no state (UnmarshalViewState), holds a --enable-dedup duplicate only a
// state binds in an upload's root (FileEntry.dupKey): one recording a
// checksum at a key in the root of another upload than m's, under m's
// prefix as path.Join cleaned it. A view binds its own upload's duplicates
// with no state (ownDuplicateKey). The #2775 review, round 6, 1: a build
// before #2704, as v0.54.0, saved a fleet writer's view with no state, and
// read back so it reads such a duplicate under the prefix as typed, where
// nothing is stored, so the view is read from its versions again.
func StatelessDuplicate(m *Manifest) bool {
	c := cleanedPrefix(m.Prefix)
	if c == "" {
		return false
	}
	for i := range m.Files {
		f := &m.Files[i]
		rel, ok := strings.CutPrefix(strings.TrimLeft(f.S3Key, "/"), c+"/"+uploadsDir)
		id, _, nested := strings.Cut(rel, "/")
		if ok && nested && f.IsDuplicate && !f.dupKey && f.Checksum != "" && id != m.UploadID && IsUploadIDSegment(id) {
			return true
		}
	}
	return false
}

// MarshalViewState encodes what m, as a merged view of a chain (MergeChain,
// MergeView), knows of itself and its entries beyond what its JSON keeps:
// the prefix and bucket of the version that recorded each entry, whether
// its key is a full key or one a direct upload before #2052 stored under
// the prefix as path.Join cleaned it, or, of a --enable-dedup duplicate,
// another file of its upload stored there (FileEntry.dupKey, the #2775
// review, round 3), its depth in the chain, the format
// version that wrote each chunk, and which files are a compacted version's
// of the uploads a prune merged into it, which MarkCachedView judges again
// (#2704). A view read back from its JSON alone, as a
// fleet writer's manifest cache read it, resolved such keys by the newest
// version's prefix and format: x//y/x/y/uploads/<id>/files/a.txt for a file
// stored at x/y/uploads/<id>/files/a.txt, which was never written, so the
// writer took the file for lost and uploaded a full version.
//
// It returns nil where m knows nothing beyond its JSON, as a version read
// on its own. UnmarshalViewState sets what it encodes on the manifest m's
// JSON decodes to.
func MarshalViewState(m *Manifest) (json.RawMessage, error) {
	if m == nil {
		return nil, errors.New("manifest: view state: nil manifest")
	}
	s := viewState{Version: viewStateVersion, Merged: m.merged, Compacted: m.compacted}
	for i := range m.Files {
		f := &m.Files[i]
		fs := fileState{Index: i, Path: f.Path, S3Key: f.S3Key, ChainDepth: f.chainDepth, FullKey: f.fullKey,
			CleanedKey: f.cleanedKey, DupKey: f.dupKey, DupOf: dupStateOf(f), RecordedIn: recordedOf(f.recordedIn)}
		if f.ancestorOf.root != "" {
			fs.AncestorOf = &ancestorState{Version: f.ancestorOf.version, Root: f.ancestorOf.root}
		}
		if fs.ChainDepth != 0 || fs.FullKey || fs.CleanedKey || fs.DupKey || fs.RecordedIn != nil || fs.AncestorOf != nil {
			s.Files = append(s.Files, fs)
		}
	}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		cs := chunkState{Index: i, S3Key: c.S3Key, WriterVersion: c.writerVersion, RecordedIn: recordedOf(c.recordedIn)}
		if cs.WriterVersion != "" || cs.RecordedIn != nil {
			s.Chunks = append(s.Chunks, cs)
		}
	}
	if !s.Merged && !s.Compacted && len(s.Files) == 0 && len(s.Chunks) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("manifest: marshal view state: %w", err)
	}
	return data, nil
}

// UnmarshalViewState sets on m, as decoded from the JSON of a view, what
// data, as MarshalViewState encoded it of that view, records (#2704). Empty
// data records nothing. It refuses data that doesn't describe m, and then
// sets nothing: an entry it names that m doesn't hold at that index, with
// that path and key, entries out of order, a negative depth, a key read as
// a duplicate's in its upload's root for an entry that can't be one
// (stateDupKey), or a merged file of no version, or of a root that isn't an
// upload ID. A merged file is read under the prefix as typed until
// MarkCachedView judges it.
func UnmarshalViewState(m *Manifest, data []byte) error {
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
		return fmt.Errorf("manifest: view state: version %d, of a build before this one's %d, which kept no "+
			"duplicate's binding: read the view from its versions again", s.Version, viewStateVersion)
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
		case fs.DupKey && !stateDupKey(m, &m.Files[fs.Index], fs.RecordedIn.entryPrefix(), fs.DupOf.record(), fs.CleanedKey):
			// #2775 review, round 4: held to what binds the entry itself.
			// Round 5: in the root, and the layout, of the version that
			// recorded it.
			return fmt.Errorf("manifest: view state: file %d: read in its upload's root as a duplicate, which it "+
				"can't be: no duplicate recording a SHA-256 at a plain key of a file the upload of the version that "+
				"recorded it stored there, in that version's format", fs.Index)
		case fs.DupOf != nil && !fs.DupKey:
			return fmt.Errorf("manifest: view state: file %d: the version that recorded a duplicate it isn't read as", fs.Index)
		case fs.AncestorOf != nil && (fs.AncestorOf.Version == "" || !IsUploadIDSegment(fs.AncestorOf.Root)):
			return fmt.Errorf("manifest: view state: file %d: a merged file of version %q, of root %q", fs.Index,
				fs.AncestorOf.Version, fs.AncestorOf.Root)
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
	m.merged, m.compacted = s.Merged, s.Compacted
	for _, fs := range s.Files {
		f := &m.Files[fs.Index]
		f.chainDepth, f.fullKey, f.cleanedKey, f.dupKey = fs.ChainDepth, fs.FullKey, fs.CleanedKey, fs.DupKey
		f.dupOf = fs.DupOf.record()
		f.recordedIn = fs.RecordedIn.entryPrefix()
		f.ancestorKey, f.ancestorErr, f.ancestorOf = false, nil, ancestorRoot{} // judged again (MarkCachedView)
		if a := fs.AncestorOf; a != nil {
			f.ancestorOf = ancestorRoot{version: a.Version, root: a.Root}
		}
	}
	for _, cs := range s.Chunks {
		c := &m.Chunks[cs.Index]
		c.writerVersion, c.recordedIn = cs.WriterVersion, cs.RecordedIn.entryPrefix()
	}
	return nil
}
