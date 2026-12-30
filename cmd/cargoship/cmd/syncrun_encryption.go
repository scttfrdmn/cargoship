package cmd

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// droppedEncryptionWarning is the heartbeat warning of a cycle that started a
// new dataset because drop_encryption is set (#1641), in place of the one
// prev names.
func droppedEncryptionWarning(prev previousManifestResolution) string {
	m := prev.manifest
	if m == nil {
		m = prev.identity
	}
	return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset with a full "+
		"version, with weaker encryption than upload %s, the newest version of %s. That dataset stays as it is, and "+
		"the new one doesn't build on it", m.UploadID, datasetOf(m))
}

// datasetOf names m's dataset.
func datasetOf(m *manifest.Manifest) string {
	if m.DatasetID != "" {
		return "dataset " + m.DatasetID
	}
	return "its dataset"
}

// prefixObjects is what a fleet writer's role may do with its own prefix
// besides write to it: list it, and HEAD and GET its manifest objects, which
// a HEAD does without a KMS key (fleet.WriterIAMPolicy), and what a role that
// may read the bucket's default encryption reads it with (bucketDefaultKey).
// A minted role may not read that.
type prefixObjects interface {
	storedKeyAPI
	manifest.S3ObjectReader
}

// plaintextReader reads upload uploadID's plaintext manifest under a
// writer's prefix, as a write-only role may since v0.51.0 (#1561), and
// returns it with the key of the object it read.
type plaintextReader func(ctx context.Context, uploadID string) (m *manifest.Manifest, key string, err error)

// prefixUpload is an upload whose final manifest is listed under a writer's
// prefix.
type prefixUpload struct {
	id     string
	key    string // its manifest object: the encrypted one, when it has one
	sealed bool   // it has an encrypted manifest
	stored time.Time
}

// listPrefixUploads lists the uploads under prefix with a final manifest, in
// each layout a reader accepts, newest first. S3 times an object to the
// second, so of two stored in the same one, an upload with an encrypted
// manifest is taken as the newer: the check it is for doesn't pass on a
// guess. unlisted are the layouts S3 refused the listing of; any other
// failure is returned.
func listPrefixUploads(ctx context.Context, c s3ListObjectsAPI, bucket, prefix string) (ups []prefixUpload,
	unlisted []string, err error) {
	at := map[string]int{}
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(lp)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if isAccessDenied(err) {
				unlisted = append(unlisted, lp)
				break
			}
			if err != nil {
				return nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, lp, err)
			}
			for _, o := range page.Contents {
				id, name, ok := manifest.UploadIDFromKey(lp, aws.ToString(o.Key))
				if !ok || !isFinalManifestName(name) {
					continue
				}
				sealed := name == manifest.EncryptedManifestFileNameGZ || name == manifest.EncryptedManifestFileName
				i, seen := at[id]
				if !seen {
					i, at[id] = len(ups), len(ups)
					ups = append(ups, prefixUpload{id: id})
				}
				u := &ups[i]
				if sealed && !u.sealed || u.key == "" {
					u.key, u.sealed = aws.ToString(o.Key), u.sealed || sealed
				}
				if t := aws.ToTime(o.LastModified); t.After(u.stored) {
					u.stored = t
				}
			}
		}
	}
	sort.SliceStable(ups, func(i, j int) bool {
		if !ups[i].stored.Equal(ups[j].stored) {
			return ups[i].stored.After(ups[j].stored)
		}
		return ups[i].sealed && !ups[j].sealed
	})
	return ups, unlisted, nil
}

// headKMSKey is the KMS key S3 reports out's object stored under, "" for one
// not under SSE-KMS. S3 reports a key ARN, the AWS managed key's too, which
// only KMS tells from a customer managed key's.
func headKMSKey(out *s3.HeadObjectOutput) string {
	if !strings.HasPrefix(string(out.ServerSideEncryption), string(types.ServerSideEncryptionAwsKms)) {
		return ""
	}
	return aws.ToString(out.SSEKMSKeyId)
}

// prefixJudgment is what a writer's prefix shows of the watch path a cycle
// would start a new dataset of (judgePrefix).
type prefixJudgment struct {
	bucket, prefix string
	// sealed is an upload with an encrypted manifest stored after every
	// version of the watch path the writer can read, and sealedKey the KMS
	// key S3 reports that manifest under, "" when it showed none.
	sealed    *prefixUpload
	sealedKey string
	// own is the newest version of the watch path the writer can read,
	// stored after every encrypted manifest, and ownAt its manifest object.
	own   *manifest.Manifest
	ownAt prefixUpload
	// unread are the plaintext manifests stored after own, or with none, any,
	// that S3 or KMS refused the writer, so it can't tell which watch path's
	// they are, or how they are stored.
	unread int
	// untrusted are the plaintext manifests of another watch path, by what
	// they record, stored after own, or with none, any, that aren't stored
	// the way CargoShip stores one (manifest.CheckWrittenManifest), so what
	// they record isn't trusted (#3001 review, round 5, item 2).
	untrusted []prefixUpload
	// unlisted are the layouts S3 refused the listing of.
	unlisted []string
	// read is the count of plaintext manifests read, of any watch path, and
	// denied of those S3 refused the writer, for a config with no customer
	// managed key.
	read, denied int
	// blind is set when the writer can see no version of the watch path,
	// nor any encrypted manifest, and something stored there may be one
	// (#3062): S3 refused it the listing of a layout, or a manifest. Another
	// watch path's manifest it read shows nothing of this one's, and a copy
	// or a plant can store one (#3081 review, item 1); a layout it may not
	// list may hold the watch path's versions, as the legacy one holds those
	// made before v0.44.0, though the other shows none (item 2).
	blind bool
}

// location is the S3 URL of u's manifest object under j's bucket.
func (j prefixJudgment) location(u prefixUpload) string {
	return "s3://" + j.bucket + "/" + u.key
}

// judgePrefix looks at what is stored under a writer's prefix for a cycle,
// with key the KMS key its config names, that would start a new dataset of
// its watch path (#3001). The uploads are taken newest first:
//   - an encrypted manifest names no watch path the writer can read, but
//     only a customer managed key with encrypt_manifest seals one: before any
//     version of the watch path, it is sealed;
//   - a plaintext manifest is read: one of the watch path is own, which a
//     weaker setting than an encrypted manifest's, aws/s3 or none, always
//     stores; one of another watch path is passed over; one S3 or KMS
//     refuses the writer, or that is under a KMS key that won't be usable
//     again (isKeyStateRefusal), is counted in unread, for a config with no
//     customer managed key, which a manifest under such a key could be
//     stronger than.
//
// #3001 review, round 4, item 3: nothing authenticates a plaintext manifest,
// so the watch path's own is judged by what it records only when it is
// stored as CargoShip stores one, as the version a cycle builds on is
// (checkCachedParent, manifest.CheckWrittenManifest). One that records an
// encrypted manifest, when none is stored, or that records a KMS key and is
// stored outside KMS, is refused with an untrustedOwnError. Round 5, item 2:
// another watch path's that isn't is passed over, as any other watch path's
// is, and counted in untrusted: what it records is no version of this one,
// and a copy, an old binary or a plant can store one. A manifest stored as
// CargoShip stores one can't be told from a genuine one: under the AWS
// managed key, which anyone who may write to the bucket may use, recording
// that key or none, as a drop_encryption version is stored.
//
// A layout S3 refuses the listing of is counted in unlisted, and the others
// are judged. When the writer finds no version of the watch path, and no
// encrypted manifest, while S3 refused it a layout or a manifest, it can't
// see how the watch path's versions are stored, and the judgment is blind
// (#3062, #3081 review). Any other failure is returned: the cycle can't
// tell.
func judgePrefix(ctx context.Context, c prefixObjects, read plaintextReader, p syncRunParams,
	key string) (prefixJudgment, error) {
	j := prefixJudgment{bucket: p.bucket, prefix: p.prefix}
	root, err := manifest.DirectoryRoot(p.sourcePath)
	if err != nil {
		return j, fmt.Errorf("resolve the watch path %s: %w", p.sourcePath, err)
	}
	ups, unlisted, err := listPrefixUploads(ctx, c, p.bucket, p.prefix)
	if err != nil {
		return j, err
	}
	j.unlisted = unlisted
	if len(unlisted) == len(manifest.UploadsPrefixes(p.prefix)) {
		j.blind = true
		return j, nil
	}
	customer := key != "" && !encryption.IsAWSManagedS3Key(key)
	for i, u := range ups {
		if u.sealed {
			j.sealed = &ups[i]
			if out, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.bucket),
				Key: aws.String(u.key)}); err == nil {
				j.sealedKey = headKMSKey(out)
			}
			return j, nil
		}
		m, at, err := read(ctx, u.id)
		switch {
		case manifest.IsNotFound(err):
			continue // deleted since the listing
		case isAccessDenied(err) || isKeyStateRefusal(err):
			if !customer {
				j.unread++
				if isAccessDenied(err) {
					j.denied++
				}
			}
			continue
		case err != nil:
			return j, fmt.Errorf("read the manifest of upload %s, %s: %w", u.id, j.location(u), err)
		}
		j.read++
		if at != "" {
			u.key = at // the object read, which a HEAD judges
		}
		own := manifest.LatestForRoot([]*manifest.Manifest{m}, root).Latest != nil
		cerr := manifest.CheckWrittenManifest(ctx, c, p.bucket, m, []string{u.key})
		switch {
		case own && errors.Is(cerr, manifest.ErrManifestDowngrade):
			return j, &untrustedOwnError{uploadID: u.id, key: u.key, err: cerr}
		case own && cerr != nil:
			return j, cerr
		case own:
			j.own, j.ownAt = m, u
			return j, nil
		case errors.Is(cerr, manifest.ErrManifestDowngrade):
			j.untrusted = append(j.untrusted, u)
		}
	}
	// Every return above judged a version of the watch path, or an
	// encrypted manifest: here it saw neither.
	j.blind = j.denied > 0 || len(j.unlisted) > 0
	return j, nil
}

// untrustedOwnError is judgePrefix's refusal of the watch path's newest
// version, whose manifest isn't stored the way CargoShip stores one
// (manifest.CheckWrittenManifest). It says what the manifest records and how
// it is stored in its own words (#3001 review, round 5, item 1): the
// check's UnauthenticatedManifestError says, for a copy, to store its
// objects again under the key the manifest records, and so stored, a
// planted manifest passes the check and clears the next cycle.
type untrustedOwnError struct {
	uploadID string
	key      string // its manifest object
	err      error  // the check's refusal, manifest.ErrManifestDowngrade
}

func (e *untrustedOwnError) Error() string {
	var u *manifest.UnauthenticatedManifestError
	if !errors.As(e.err, &u) {
		return e.err.Error() // a manifest that records an encrypted one, which isn't stored
	}
	return fmt.Sprintf("upload %s's plaintext manifest %s, the newest version of the watch path that this writer can "+
		"read, records its data stored %s, but is stored %s. CargoShip has stored such a manifest under its data key "+
		"since v0.44.0, and nothing authenticates a plaintext manifest, so this one may have been planted, or have "+
		"replaced an encrypted manifest, by someone who can't use the key: it is not trusted", e.uploadID, u.Location,
		u.Data, u.Manifest)
}

func (e *untrustedOwnError) Unwrap() error { return e.err }

// notGenuineWay is what to do with u's manifest, under bucket, when it isn't
// genuine (#3001 review, round 6). A plaintext manifest stored where its
// upload's encrypted one was deleted leaves the upload with no manifest when
// it is removed, so the next cycle judges an older version of the watch
// path, which may be weaker: the downgrade #3001 refuses, reached by
// following the refusal. So what it replaced is put back first, by removing
// the delete marker over it, which makes that version current again as it
// was stored, under its key and at its time; a copy would store it again.
// The manifest itself is removed by its version, so that an earlier one at
// its key, which it may have replaced too, is current again. With nothing
// to put back, it stays. refused says the cycle was refused, which the next
// one checks again; otherwise drop_encryption let it go ahead.
func notGenuineWay(bucket string, u *untrustedOwnError, refused bool) string {
	dir := u.key[:strings.LastIndex(u.key, "/")+1]
	sealed := dir + manifest.EncryptedManifestFileNameGZ
	del := func(key, version string) string {
		return fmt.Sprintf("`aws s3api delete-object --bucket %s --key %s --version-id %s`", shellArg(bucket),
			shellArg(key), version)
	}
	then, stays := "the upload is then as it was", ""
	if refused {
		then, stays = "the next cycle then judges the prefix again", ", and the cycle stays refused"
	}
	return fmt.Sprintf("If it isn't genuine, don't remove it until you know what it replaced: upload %s without it "+
		"may leave an older version of the watch path, maybe a weaker one, as the newest. `aws s3api "+
		"list-object-versions --bucket %s --prefix %s` lists every version of the upload's objects, and the delete "+
		"markers over them. If its encrypted manifest, s3://%s/%s, shows a delete marker over an earlier version, put "+
		"that version back first, by removing the delete marker, which makes it current again as it was stored, "+
		"under its key and at its time, as a copy wouldn't: %s, with the VersionId of the delete marker. Then remove "+
		"this manifest by its own version, the one the listing marks IsLatest, which makes an earlier version at its "+
		"key current again, if there is one: %s. The order matters: removed first, it leaves the upload with no "+
		"manifest until the encrypted one is back, and a cycle in between judges an older version. Object Lock may "+
		"refuse that removal until the manifest's retention ends; with the encrypted manifest back, a cycle judges "+
		"the upload by it anyway. Remove it the "+
		"same way when the listing shows an earlier version at its key and no encrypted manifest, or shows no other "+
		"object of the upload, no earlier version and no delete marker, so that it replaced nothing. Either way, %s. Otherwise, "+
		"as in a bucket that keeps no object versions, there is nothing to put back: leave it in place%s",
		u.uploadID, shellArg(bucket), shellArg(dir), bucket, sealed, del(sealed, "DELETE_MARKER_VERSION_ID"),
		del(u.key, "MANIFEST_VERSION_ID"), then, stays)
}

// isKeyStateRefusal reports whether err is S3's refusal of a GET of an
// object under a KMS key that won't be usable again without its owner: one
// that is disabled, deleted, or pending deletion. S3 gives KMS's code, with
// "KMS." before it. Only a customer managed key is in such a state: AWS
// keeps its managed keys enabled (#3001 review, round 4, item 2).
//
// Round 5, item 3: KMSInvalidStateException is also a key in a custom key
// store that is disconnected, or a multi-Region replica still being created
// or updated, which a later request may read. So it counts only when its
// message says the key is pending deletion (isPendingDeletion); any other is
// a failure, for the next cycle to check again.
func isKeyStateRefusal(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch strings.TrimPrefix(apiErr.ErrorCode(), "KMS.") {
	case "DisabledException", "NotFoundException":
		return true
	case "KMSInvalidStateException":
		return isPendingDeletion(apiErr.ErrorMessage())
	}
	return false
}

// isPendingDeletion reports whether msg, KMS's message of a refusal, says
// the key is pending deletion. KMS words it as the developer guide's "Key
// states of AWS KMS keys" table does, "<key ARN> is pending deletion (or
// pending replica deletion)"; the emulator names the state: is in state
// "PendingDeletion". The SDK passes the message through
// (types.KMSInvalidStateException).
func isPendingDeletion(msg string) bool {
	m := strings.ToLower(msg)
	for _, s := range []string{"is pending deletion", "is pending replica deletion", `"pendingdeletion"`,
		`"pendingreplicadeletion"`} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// refuseNewDatasetDowngrade is refuseFleetEncryptionDowngrade for a cycle
// that starts a new dataset because its writer can't read every manifest
// under its prefix and has no record of the watch path's dataset (#1939),
// and so no version to judge (#3001). An agent whose state directory was
// lost has lost its config baseline as well, so a pulled config that weakens
// the encryption, as an older signed one served again does, isn't refused
// when it is pulled. The cycle stored the next version of a dataset kept
// under a customer managed key, with encrypted manifests, under the AWS
// managed key, or the bucket's default, with a plaintext manifest.
//
// The writer may list its prefix, and read its plaintext manifests, so the
// cycle judges what it can show of the watch path there (judgePrefix), and
// refuses only on what is certain. An encrypted manifest stored after every
// version of the watch path the writer can read may be the watch path's
// newest version, and only a customer managed key with encrypt_manifest
// seals one, so the cycle is refused. The newest version of the watch path,
// stored after every encrypted manifest, is judged as refuseWeakerEncryption
// judges the version a cycle builds on, by the encryption its manifest
// records: one stored under the config's setting, as a drop_encryption cycle
// stores one, isn't refused, so a deliberate move stays made. A manifest
// stored as CargoShip doesn't store one isn't judged by what it records, and
// refuses the cycle (judgePrefix), as does a check that fails. drop_encryption
// is the way past a refusal, as there, and each refusal names it. A writer
// that can see nothing of how its versions are stored (#3062) is refused a
// config that names the AWS managed key (blindDowngradeError). It returns
// the heartbeat warning of a cycle that goes past one with drop_encryption,
// or that couldn't look at everything stored there (uncheckedWarning).
func refuseNewDatasetDowngrade(ctx context.Context, p syncRunParams, prev previousManifestResolution) (string, error) {
	if p.s3Client == nil {
		return "", nil
	}
	read := func(ctx context.Context, uploadID string) (*manifest.Manifest, string, error) {
		m, src, err := manifest.DownloadPlaintextWithOptions(ctx, p.s3Client, p.bucket, p.prefix, uploadID,
			manifest.DownloadOptions{})
		return m, src.Key, err
	}
	return refuseNewDatasetDowngradeOn(ctx, p.s3Client, read, p, prev)
}

// refuseNewDatasetDowngradeOn is refuseNewDatasetDowngrade with c for p's
// S3 client, and read for its reads of a plaintext manifest.
func refuseNewDatasetDowngradeOn(ctx context.Context, c prefixObjects, read plaintextReader, p syncRunParams,
	prev previousManifestResolution) (string, error) {
	if prev.newDataset == "" || prev.manifest != nil || prev.identity != nil {
		return "", nil
	}
	key := strings.TrimSpace(p.enc.kmsKeyID)
	if key != "" && !encryption.IsAWSManagedS3Key(key) && p.enc.encryptManifest {
		return "", nil // a key of its own, which seals: another one is a rotation
	}
	j, err := judgePrefix(ctx, c, read, p, key)
	var untrusted *untrustedOwnError
	switch {
	case errors.As(err, &untrusted) && p.dropEncryption:
		return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset without "+
			"judging the versions stored under its prefix, s3://%s/%s, and it doesn't trust the watch path's newest "+
			"version there (#3001): %v. %s. %s", p.bucket, p.prefix, err, untrustedWay,
			notGenuineWay(p.bucket, untrusted, false)), nil
	case err != nil && p.dropEncryption:
		return "", nil
	case untrusted != nil:
		// Round 5, item 1: what to do either way, and never to store it
		// again, which would make a planted one pass the check.
		return "", fmt.Errorf("refusing to start a new dataset of the watch path under s3://%s/%s: this writer can't "+
			"read every manifest there, and %s, so it judges the watch path's newest version stored there by the "+
			"encryption its manifest records before it stores one with weaker encryption, and it doesn't trust that "+
			"manifest (#3001): %w. %s. %s. Set drop_encryption: true on this watch path and re-sign the config "+
			"(--drop-encryption in flag mode) only if it is genuine, or if you accept what it costs: the cycle stores "+
			"its new dataset under the config's encryption, beside upload %s, which may have been stronger, and puts "+
			"nothing back. Don't store it again under a KMS key to get past this: a manifest stored that way passes "+
			"this check, whoever wrote it. %s", p.bucket, p.prefix, prev.newDataset, err, untrustedWay,
			notGenuineWay(p.bucket, untrusted, true), untrusted.uploadID, lostBaseline)
	case err != nil:
		return "", fmt.Errorf("refusing to start a new dataset of the watch path under s3://%s/%s: this writer can't "+
			"read every manifest there, and %s, so it checks how the versions stored under its prefix are encrypted "+
			"before it stores one with weaker encryption than theirs, and it couldn't (#3001): %w. The next cycle checks "+
			"again. %s %s", p.bucket, p.prefix, prev.newDataset, err, lostBaseline, dropUnchecked)
	case j.sealed != nil && p.dropEncryption:
		return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset with a "+
			"full version, with weaker encryption than upload %s, stored under the prefix with an encrypted manifest. "+
			"The versions stored there stay as they are, and the new dataset doesn't build on them (#3001)",
			j.sealed.id), nil
	case j.sealed != nil:
		return "", sealedDowngradeError(p, prev, j, key)
	case j.blind && encryption.IsAWSManagedS3Key(key) && p.dropEncryption:
		return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset under %s, "+
			"the AWS managed key, though it couldn't check the encryption of any version of the watch path under its "+
			"prefix, s3://%s/%s: %s (#3062). The versions stored there stay as they are, and the new dataset doesn't build "+
			"on them", key, p.bucket, p.prefix, blindWhy(j)), nil
	case j.blind && encryption.IsAWSManagedS3Key(key):
		return "", blindDowngradeError(p, prev, j, key)
	}
	if j.own != nil {
		if err := ownDowngradeError(ctx, c, p, prev, j, key); err != nil {
			if !p.dropEncryption {
				return "", err
			}
			return joinWarnings(droppedEncryptionWarning(previousManifestResolution{manifest: j.own}),
				uncheckedWarning(j)), nil
		}
	}
	return uncheckedWarning(j), nil
}

// blindDowngradeError is refuseNewDatasetDowngrade's refusal of a cycle
// whose config names key, the AWS managed key, by a writer that can see
// nothing of how the versions under its prefix are encrypted (j.blind,
// #3062). Every principal in the account may use that key through S3, so a
// version under it is no stronger than its s3:GetObject; a config that names
// it, which validate-config warns of, is rare, and may be an older one served
// again. A config with no key, or no encrypt_manifest, goes ahead, and
// uncheckedWarning says why it couldn't check.
func blindDowngradeError(p syncRunParams, prev previousManifestResolution, j prefixJudgment, key string) error {
	return fmt.Errorf("refusing to start a new dataset of the watch path under s3://%s/%s with %s, the AWS managed "+
		"key, which every principal in the account may use through S3. This writer can't read every manifest there, "+
		"and %s, so it checks how the versions stored under its prefix are encrypted before it stores one under that "+
		"key, and it can see no version of the watch path there: %s (#3062). That includes a first cycle of the watch path, which it can't "+
		"tell from one after its manifest cache was lost. %s, and the next cycle checks again. %s %s", p.bucket,
		p.prefix, key, prev.newDataset, blindWhy(j), blindGrant(j), lostBaseline, dropUnchecked)
}

// blindWhy is what kept a blind writer (j.blind) from seeing how the
// versions under its prefix are encrypted.
func blindWhy(j prefixJudgment) string {
	var why []string
	if j.denied > 0 {
		s := fmt.Sprintf("S3 refused it the plaintext %s of %d %s stored there", plural(j.unread, "manifest",
			"manifests"), j.unread, plural(j.unread, "upload", "uploads"))
		if j.read > 0 {
			s += ", and no manifest it read is the watch path's"
		}
		why = append(why, s)
	}
	if len(j.unlisted) > 0 {
		why = append(why, "S3 refused it the listing of "+j.unlistedAt())
	}
	return strings.Join(why, ", and ")
}

// unlistedAt names the layouts S3 refused j's writer the listing of.
func (j prefixJudgment) unlistedAt() string {
	at := make([]string, 0, len(j.unlisted))
	for _, lp := range j.unlisted {
		at = append(at, "s3://"+j.bucket+"/"+lp)
	}
	return strings.Join(at, " and ")
}

// blindGrant says what a blind writer's role needs for it to see how the
// versions under its prefix are encrypted.
func blindGrant(j prefixJudgment) string {
	var grant []string
	if j.denied > 0 {
		grant = append(grant, "S3 refuses that read to a writer policy made before v0.51.0, which has no "+
			"s3:GetObject on its manifests (#1561), and to one that doesn't name the KMS key a manifest is stored "+
			"under: give its role the policy `cargoship ghostship iam-policy --write-only` prints, with --kms-key-arn "+
			"for the key its versions are stored under")
	}
	if len(j.unlisted) > 0 {
		grant = append(grant, "Its role needs s3:ListBucket on its own prefix, which covers "+j.unlistedAt()+
			": the policy `cargoship ghostship iam-policy --write-only` prints grants it, as the one `ghostship init "+
			"--mint` attaches does")
	}
	return strings.Join(grant, ". ")
}

// lostBaseline is what a refusal of a cycle that starts a new dataset says
// of the config it runs (#3001).
const lostBaseline = "An agent whose state directory was lost has no saved config baseline to check a pulled config " +
	"against, so a config that weakens the encryption, such as an older signed one served again, is run as it is: " +
	"if it wasn't meant to, publish the current one."

// dropUnchecked is the way past a refusal of a cycle that starts a new
// dataset whose check couldn't judge the versions stored under its prefix
// (#3001 review, round 4, item 2), and what it costs.
const dropUnchecked = "To start the new dataset without this check, set drop_encryption: true on this watch path and " +
	"re-sign the config (--drop-encryption in flag mode): the cycle stores its version under the config's " +
	"encryption, even beside a version stored with stronger, and the versions stored under the prefix stay as they are"

// untrustedWay is how a cycle that found a manifest it doesn't trust says to
// tell whether it is genuine (#3001 review, round 4, item 3). It never says
// to store one again (round 5, item 1).
const untrustedWay = "Before you trust a plaintext manifest that isn't stored the way CargoShip stores one, find out " +
	"who stored it and how: in a bucket that keeps object versions, aws s3api list-object-versions on its upload's " +
	"prefix shows whether it replaced or was stored beside another object, such as an encrypted manifest, and " +
	"CloudTrail data events, where they are on, show who stored it. One you don't know to be genuine may have been " +
	"planted by someone who may write to the bucket"

// sealedDowngradeError is refuseNewDatasetDowngrade's refusal of a cycle
// whose config, with key its KMS key, weakens the encryption of j.sealed, an
// encrypted manifest stored after every version of the watch path the writer
// can read.
func sealedDowngradeError(p syncRunParams, prev previousManifestResolution, j prefixJudgment, key string) error {
	var would, settings, flags []string
	if !p.enc.encryptManifest {
		would = append(would, "write a plaintext manifest, which lists the file names in the clear")
		settings, flags = append(settings, "encrypt_manifest: true"), append(flags, "--encrypt-manifest")
	}
	switch {
	case key == "":
		would = append(would, "store its data under the bucket's default encryption")
	case encryption.IsAWSManagedS3Key(key):
		would = append(would, fmt.Sprintf("store its data under %s, the AWS managed key, which every principal in the "+
			"account may use through S3, so s3:GetObject alone would read it", key))
	}
	var with string
	if key == "" || encryption.IsAWSManagedS3Key(key) {
		settings, flags = append(settings, "s3_config.kms_key_id"), append(flags, "--kms-key-id")
		with = ", with the customer managed key the versions stored before are under"
		if j.sealedKey != "" {
			with += " (S3 reports " + j.sealedKey + ")"
		}
	}
	shown := fmt.Sprintf("Its listing shows that upload %s stored an encrypted manifest, %s", j.sealed.id,
		j.location(*j.sealed))
	if j.sealedKey != "" {
		shown += ", which S3 reports stored under KMS key " + j.sealedKey
	}
	return fmt.Errorf("%w: this writer can't read every manifest under s3://%s/%s, and %s, so this cycle would start "+
		"a new dataset of the watch path, and it can't tell which watch path's an encrypted manifest is. %s, and it can "+
		"read no version of the watch path stored after it, so that may be the watch path's newest version. This "+
		"cycle would %s. Set %s in the signed config again (%s in flag mode)%s, to keep the encryption. %s To weaken it "+
		"on purpose, set drop_encryption: true on this watch path and re-sign the config (--drop-encryption in flag "+
		"mode): the cycle starts the new dataset under the config's encryption, and the versions stored under the "+
		"prefix stay as they are (#3001)", ErrUsage, p.bucket, p.prefix, prev.newDataset, shown,
		strings.Join(would, ", and "), strings.Join(settings, " and "), strings.Join(flags, " and "), with, lostBaseline)
}

// ownDowngradeError is refuseNewDatasetDowngrade's judgment of j.own, the
// newest version of the watch path, which is refuseWeakerEncryption's of the
// version a cycle builds on, by the encryption its manifest records. A
// config with no key stores its data under the bucket's default encryption,
// so the move from a key isn't refused when the writer can show that the
// default is a customer managed key, as an alias outside alias/aws/ is, or
// the key the version is stored under. A key ARN shows neither: only KMS
// tells the AWS managed key's ARN from another key's.
func ownDowngradeError(ctx context.Context, c prefixObjects, p syncRunParams, prev previousManifestResolution,
	j prefixJudgment, key string) error {
	var shownKey string
	var headed bool
	shown := func() string { // what S3 reports the version's manifest object stored under
		if !headed {
			headed = true
			if out, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.bucket),
				Key: aws.String(j.ownAt.key)}); err == nil {
				shownKey = headKMSKey(out)
			}
		}
		return shownKey
	}
	var bucketDefault string
	if e := j.own.Encryption; key == "" && e != nil && e.DataKMSKeyID != "" {
		d, desc, err := bucketDefaultKey(ctx, c, p.bucket)
		switch {
		case err != nil:
			bucketDefault = fmt.Sprintf(" This cycle's config names no KMS key, so its data would go under the bucket's "+
				"default encryption, and this writer couldn't %v, so it can't show that the default is under that key.", err)
			if isAccessDenied(err) {
				// #3064: the writer policy grants the read since v0.57.0.
				bucketDefault += " A writer policy that ghostship init or iam-policy made before v0.57.0 doesn't grant " +
					"s3:GetEncryptionConfiguration: give this writer the one 'cargoship ghostship iam-policy' emits now " +
					"(with --write-only for one ghostship init made) (#3064)."
			}
		case isCustomerAlias(d) || encryption.SameKey(d, e.DataKMSKeyID) || encryption.SameKey(d, shown()):
			return nil
		default:
			bucketDefault = fmt.Sprintf(" This cycle's config names no KMS key, so its data would go under the bucket's "+
				"default encryption, which S3 reports as %s, and this writer can't show that that is a customer managed "+
				"key: only KMS tells the AWS managed key's ARN from another key's.", desc)
		}
	}
	version := fmt.Sprintf("upload %s, the newest version of the watch path that this writer can read under its "+
		"prefix, %s, stored after every encrypted manifest there,", j.own.UploadID, j.location(j.ownAt))
	err := refuseWeakerEncryption(j.own, version, fleetEncryptionWay(j.own), key, p.enc.encryptManifest, shown)
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w. This writer can't read every manifest under s3://%s/%s, and %s, so this cycle would start "+
		"a new dataset of the watch path (#3001).%s %s", err, p.bucket, p.prefix, prev.newDataset, bucketDefault,
		lostBaseline)
}

// isCustomerAlias reports whether key is a KMS alias, or alias ARN, outside
// alias/aws/, which AWS keeps for its managed keys: an alias of a customer
// managed key.
func isCustomerAlias(key string) bool {
	name := key
	if i := strings.Index(key, ":alias/"); strings.HasPrefix(key, "arn:") && i >= 0 {
		name = key[i+1:]
	}
	return strings.HasPrefix(name, "alias/") && !strings.HasPrefix(name, "alias/aws/") && len(name) > len("alias/")
}

// uncheckedWarning is the heartbeat warning of a cycle that starts a new
// dataset and couldn't look at everything stored under its prefix (j): the
// manifests S3 or KMS refused its writer, and the layouts S3 refused it the
// listing of (#3001). "" when it looked at everything.
func uncheckedWarning(j prefixJudgment) string {
	var couldnt []string
	if j.unread > 0 {
		s := fmt.Sprintf("S3 refused this writer the plaintext %s of %d %s stored there",
			plural(j.unread, "manifest", "manifests"), j.unread, plural(j.unread, "upload", "uploads"))
		if j.own != nil {
			s += ", after upload " + j.own.UploadID + ", the newest version of the watch path it could read"
		}
		couldnt = append(couldnt, s)
	}
	if n := len(j.untrusted); n > 0 {
		at := make([]string, 0, n)
		for _, u := range j.untrusted {
			at = append(at, "upload "+u.id+", "+j.location(u))
		}
		s := fmt.Sprintf("the plaintext %s of %d %s stored there, which %s another watch path, %s stored the way "+
			"CargoShip stores one, so this writer doesn't trust what %s: %s", plural(n, "manifest", "manifests"), n,
			plural(n, "upload", "uploads"), plural(n, "names", "name"), plural(n, "isn't", "aren't"),
			plural(n, "it records", "they record"), strings.Join(at, ", and "))
		if j.own != nil && j.unread == 0 {
			s += ", after upload " + j.own.UploadID + ", the newest version of the watch path it could read"
		}
		couldnt = append(couldnt, s)
	}
	if len(j.unlisted) > 0 {
		couldnt = append(couldnt, "S3 refused it the listing of "+j.unlistedAt())
	}
	if len(couldnt) == 0 {
		return ""
	}
	which := "every version"
	if j.blind {
		which = "any version of the watch path" // #3062
	}
	w := fmt.Sprintf("this cycle starts a new dataset of the watch path, and it couldn't check %s stored under its "+
		"prefix, s3://%s/%s, for stronger encryption than its config names: %s. It refuses only for what it can show, "+
		"so it went ahead (#3001, #3062). A version there under a customer managed key, or with an encrypted "+
		"manifest, when this cycle's version has neither, is one this cycle stored weaker encryption beside: aws s3api "+
		"head-object, as a principal that may, shows the key its manifest is under", which, j.bucket, j.prefix,
		strings.Join(couldnt, ", and "))
	if j.blind {
		w += ". " + blindGrant(j)
	}
	if len(j.untrusted) > 0 {
		w += ". " + untrustedWay
	}
	return w
}
