package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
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
	ReadUnrooted bool         `json:"read_unrooted,omitempty"`
	Merged       bool         `json:"merged,omitempty"`
	Compacted    bool         `json:"compacted,omitempty"`
	Files        []fileState  `json:"files,omitempty"`
	Chunks       []chunkState `json:"chunks,omitempty"`
}

// fileState is what viewState keeps of the FileEntry at Index of Files.
type fileState struct {
	Index       int            `json:"index"`
	Path        string         `json:"path"`
	S3Key       string         `json:"s3_key"`
	ChainDepth  int            `json:"chain_depth,omitempty"`
	FullKey     bool           `json:"full_key,omitempty"`
	CleanedKey  bool           `json:"cleaned_key,omitempty"`
	AncestorKey bool           `json:"ancestor_key,omitempty"`
	AncestorErr string         `json:"ancestor_err,omitempty"`
	RecordedIn  *recordedState `json:"recorded_in,omitempty"`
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

// MarshalViewState encodes what m, as a merged view of a chain (MergeChain,
// MergeView), knows of itself and its entries beyond what its JSON keeps:
// the prefix and bucket of the version that recorded each entry, whether
// its key is a full key or one a direct upload before #2052 stored under
// the prefix as path.Join cleaned it, its depth in the chain, the format
// version that wrote each chunk, and what the read that loaded the chain
// judged of its keys (#2704). A view read back from its JSON alone, as a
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
	s := viewState{ReadUnrooted: m.readUnrooted, Merged: m.merged, Compacted: m.compacted}
	for i := range m.Files {
		f := &m.Files[i]
		fs := fileState{Index: i, Path: f.Path, S3Key: f.S3Key, ChainDepth: f.chainDepth, FullKey: f.fullKey,
			CleanedKey: f.cleanedKey, AncestorKey: f.ancestorKey, RecordedIn: recordedOf(f.recordedIn)}
		if f.ancestorErr != nil {
			fs.AncestorErr = f.ancestorErr.Error()
		}
		if fs.ChainDepth != 0 || fs.FullKey || fs.CleanedKey || fs.AncestorKey || fs.AncestorErr != "" || fs.RecordedIn != nil {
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
	if !s.ReadUnrooted && !s.Merged && !s.Compacted && len(s.Files) == 0 && len(s.Chunks) == 0 {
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
// that path and key, entries out of order, or a negative depth.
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
	m.readUnrooted, m.merged, m.compacted = s.ReadUnrooted, s.Merged, s.Compacted
	for _, fs := range s.Files {
		f := &m.Files[fs.Index]
		f.chainDepth, f.fullKey, f.cleanedKey, f.ancestorKey = fs.ChainDepth, fs.FullKey, fs.CleanedKey, fs.AncestorKey
		f.recordedIn = fs.RecordedIn.entryPrefix()
		f.ancestorErr = nil
		if fs.AncestorErr != "" {
			f.ancestorErr = errors.New(fs.AncestorErr)
		}
	}
	for _, cs := range s.Chunks {
		c := &m.Chunks[cs.Index]
		c.writerVersion, c.recordedIn = cs.WriterVersion, cs.RecordedIn.entryPrefix()
	}
	return nil
}
