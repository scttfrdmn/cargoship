package manifest

// OwnObjectKeys returns the keys of every data object m's own entries name, its
// chunk keys and its file keys, resolved where m was read from (readPrefix, see
// ObjectKeys) and deduplicated in order. A compacted manifest's entries
// name objects that other uploads stored, so this is the set no other upload may
// delete while m exists (#1022). It reads m alone: what m reaches through its
// PreviousManifestID chain are its ancestors' own objects, which
// DependentUploads guards.
func OwnObjectKeys(m *Manifest, readPrefix string) []string {
	if m == nil {
		return nil
	}
	seen := make(map[string]bool, len(m.Chunks)+len(m.Files))
	var keys []string
	at := NewObjectKeys(m, readPrefix)
	add := func(k string) {
		if k == "" {
			return
		}
		k = at.Key(k)
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for i := range m.Chunks {
		add(m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		add(m.Files[i].S3Key)
	}
	return keys
}

// ReferencingUploads returns the upload IDs among all, other than exclude, whose
// own entries name any object in keys, in input order (#1022). all were read
// from readPrefix. The chain guard (DependentUploads) follows PreviousManifestID
// only, so it can't see a manifest that prune compacted: that manifest has no
// parent, yet names its former ancestors' objects by key, and deleting one of
// those ancestors removed objects a surviving version reads.
//
// An object is named at every key a read of m may find it at: its key and
// its Alternates (ObjectKeys, #1666), as delete's keysNotNamedBy counts it. A
// manifest that resolves an entry to another key than the one being deleted
// (it records another Prefix or Bucket, say) can still read the object there.
func ReferencingUploads(keys []string, all []*Manifest, readPrefix, exclude string) []string {
	if len(keys) == 0 {
		return nil
	}
	target := make(map[string]bool, len(keys))
	for _, k := range keys {
		target[k] = true
	}
	var refs []string
	for _, m := range all {
		if m == nil || m.UploadID == exclude {
			continue
		}
		if namesAny(m, readPrefix, target) {
			refs = append(refs, m.UploadID)
		}
	}
	return refs
}

// namesAny reports whether m, read from readPrefix, names an object at any
// key in target: its key, or one of its Alternates.
func namesAny(m *Manifest, readPrefix string, target map[string]bool) bool {
	at := NewObjectKeys(m, readPrefix)
	for _, k := range OwnObjectKeys(m, readPrefix) {
		if target[k] {
			return true
		}
		for _, alt := range at.Alternates(k) {
			if target[alt] {
				return true
			}
		}
	}
	return false
}
