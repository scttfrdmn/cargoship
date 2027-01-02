package fleet

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foldingIAM is a stateful IAM fake whose user and policy names are not
// distinguished by case, as IAM's aren't (the IAM API reference, CreateUser
// and CreatePolicy): each is keyed by its name lower-cased, keeps the case
// it was created with, and answers EntityAlreadyExists, NoSuchEntity and
// DeleteConflict as smithy GenericAPIError codes (#2711).
type foldingIAM struct {
	users    map[string]*foldedUser
	policies map[string]*foldedPolicy // by name, lower-cased
	nextKey  int
	// getUserErr, when set, is what GetUser returns.
	getUserErr error
}

type foldedUser struct {
	name     string
	keys     []string
	attached []string // policy ARNs
}

type foldedPolicy struct {
	name, arn   string
	attachments int32
}

func newFoldingIAM() *foldingIAM {
	return &foldingIAM{users: map[string]*foldedUser{}, policies: map[string]*foldedPolicy{}}
}

func (f *foldingIAM) user(name string) (*foldedUser, error) {
	u, ok := f.users[strings.ToLower(name)]
	if !ok {
		return nil, iamAPIErr("NoSuchEntity")
	}
	return u, nil
}

func (f *foldingIAM) policyByARN(arn string) (*foldedPolicy, error) {
	for _, p := range f.policies {
		if strings.EqualFold(p.arn, arn) {
			return p, nil
		}
	}
	return nil, iamAPIErr("NoSuchEntity")
}

func (f *foldingIAM) CreatePolicy(_ context.Context, in *iam.CreatePolicyInput, _ ...func(*iam.Options)) (*iam.CreatePolicyOutput, error) {
	name := aws.ToString(in.PolicyName)
	if _, ok := f.policies[strings.ToLower(name)]; ok {
		return nil, iamAPIErr("EntityAlreadyExists")
	}
	p := &foldedPolicy{name: name, arn: "arn:aws:iam::123456789012:policy" + aws.ToString(in.Path) + name}
	f.policies[strings.ToLower(name)] = p
	return &iam.CreatePolicyOutput{Policy: &iamtypes.Policy{Arn: aws.String(p.arn), PolicyName: aws.String(name)}}, nil
}

func (f *foldingIAM) CreateUser(_ context.Context, in *iam.CreateUserInput, _ ...func(*iam.Options)) (*iam.CreateUserOutput, error) {
	name := aws.ToString(in.UserName)
	if _, ok := f.users[strings.ToLower(name)]; ok {
		return nil, iamAPIErr("EntityAlreadyExists")
	}
	f.users[strings.ToLower(name)] = &foldedUser{name: name}
	return &iam.CreateUserOutput{User: &iamtypes.User{UserName: aws.String(name)}}, nil
}

func (f *foldingIAM) GetUser(_ context.Context, in *iam.GetUserInput, _ ...func(*iam.Options)) (*iam.GetUserOutput, error) {
	if f.getUserErr != nil {
		return nil, f.getUserErr
	}
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	return &iam.GetUserOutput{User: &iamtypes.User{UserName: aws.String(u.name), Path: aws.String(iamPath)}}, nil
}

func (f *foldingIAM) AttachUserPolicy(_ context.Context, in *iam.AttachUserPolicyInput, _ ...func(*iam.Options)) (*iam.AttachUserPolicyOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	p, err := f.policyByARN(aws.ToString(in.PolicyArn))
	if err != nil {
		return nil, err
	}
	u.attached = append(u.attached, p.arn)
	p.attachments++
	return &iam.AttachUserPolicyOutput{}, nil
}

func (f *foldingIAM) CreateAccessKey(_ context.Context, in *iam.CreateAccessKeyInput, _ ...func(*iam.Options)) (*iam.CreateAccessKeyOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	f.nextKey++
	id := "AKIAFOLD" + strconv.Itoa(f.nextKey)
	u.keys = append(u.keys, id)
	return &iam.CreateAccessKeyOutput{AccessKey: &iamtypes.AccessKey{AccessKeyId: aws.String(id),
		SecretAccessKey: aws.String("secret-" + id), UserName: aws.String(u.name)}}, nil
}

func (f *foldingIAM) ListAccessKeys(_ context.Context, in *iam.ListAccessKeysInput, _ ...func(*iam.Options)) (*iam.ListAccessKeysOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	var md []iamtypes.AccessKeyMetadata
	for _, k := range u.keys {
		md = append(md, iamtypes.AccessKeyMetadata{AccessKeyId: aws.String(k), UserName: aws.String(u.name)})
	}
	return &iam.ListAccessKeysOutput{AccessKeyMetadata: md}, nil
}

func (f *foldingIAM) DeleteAccessKey(_ context.Context, in *iam.DeleteAccessKeyInput, _ ...func(*iam.Options)) (*iam.DeleteAccessKeyOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	for i, k := range u.keys {
		if k == aws.ToString(in.AccessKeyId) {
			u.keys = append(u.keys[:i], u.keys[i+1:]...)
			return &iam.DeleteAccessKeyOutput{}, nil
		}
	}
	return nil, iamAPIErr("NoSuchEntity")
}

func (f *foldingIAM) ListAttachedUserPolicies(_ context.Context, in *iam.ListAttachedUserPoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedUserPoliciesOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	var out []iamtypes.AttachedPolicy
	for _, arn := range u.attached {
		p, err := f.policyByARN(arn)
		if err != nil {
			return nil, err
		}
		out = append(out, iamtypes.AttachedPolicy{PolicyArn: aws.String(p.arn), PolicyName: aws.String(p.name)})
	}
	return &iam.ListAttachedUserPoliciesOutput{AttachedPolicies: out}, nil
}

func (f *foldingIAM) DetachUserPolicy(_ context.Context, in *iam.DetachUserPolicyInput, _ ...func(*iam.Options)) (*iam.DetachUserPolicyOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	for i, arn := range u.attached {
		if strings.EqualFold(arn, aws.ToString(in.PolicyArn)) {
			u.attached = append(u.attached[:i], u.attached[i+1:]...)
			if p, err := f.policyByARN(arn); err == nil {
				p.attachments--
			}
			return &iam.DetachUserPolicyOutput{}, nil
		}
	}
	return nil, iamAPIErr("NoSuchEntity")
}

func (f *foldingIAM) DeleteUser(_ context.Context, in *iam.DeleteUserInput, _ ...func(*iam.Options)) (*iam.DeleteUserOutput, error) {
	u, err := f.user(aws.ToString(in.UserName))
	if err != nil {
		return nil, err
	}
	if len(u.keys) > 0 || len(u.attached) > 0 {
		return nil, iamAPIErr("DeleteConflict")
	}
	delete(f.users, strings.ToLower(u.name))
	return &iam.DeleteUserOutput{}, nil
}

func (f *foldingIAM) GetPolicy(_ context.Context, in *iam.GetPolicyInput, _ ...func(*iam.Options)) (*iam.GetPolicyOutput, error) {
	p, err := f.policyByARN(aws.ToString(in.PolicyArn))
	if err != nil {
		return nil, err
	}
	return &iam.GetPolicyOutput{Policy: &iamtypes.Policy{Arn: aws.String(p.arn), PolicyName: aws.String(p.name),
		AttachmentCount: aws.Int32(p.attachments)}}, nil
}

func (f *foldingIAM) ListPolicyVersions(_ context.Context, in *iam.ListPolicyVersionsInput, _ ...func(*iam.Options)) (*iam.ListPolicyVersionsOutput, error) {
	if _, err := f.policyByARN(aws.ToString(in.PolicyArn)); err != nil {
		return nil, err
	}
	return &iam.ListPolicyVersionsOutput{Versions: []iamtypes.PolicyVersion{{VersionId: aws.String("v1"), IsDefaultVersion: true}}}, nil
}

func (f *foldingIAM) DeletePolicyVersion(_ context.Context, _ *iam.DeletePolicyVersionInput, _ ...func(*iam.Options)) (*iam.DeletePolicyVersionOutput, error) {
	return nil, iamAPIErr("DeleteConflict") // only the default version exists
}

func (f *foldingIAM) DeletePolicy(_ context.Context, in *iam.DeletePolicyInput, _ ...func(*iam.Options)) (*iam.DeletePolicyOutput, error) {
	p, err := f.policyByARN(aws.ToString(in.PolicyArn))
	if err != nil {
		return nil, err
	}
	if p.attachments > 0 {
		return nil, iamAPIErr("DeleteConflict")
	}
	delete(f.policies, strings.ToLower(p.name))
	return &iam.DeletePolicyOutput{}, nil
}

func (f *foldingIAM) ListPolicies(_ context.Context, in *iam.ListPoliciesInput, _ ...func(*iam.Options)) (*iam.ListPoliciesOutput, error) {
	var out []iamtypes.Policy
	for _, p := range f.policies {
		if strings.HasPrefix(iamPath, aws.ToString(in.PathPrefix)) {
			out = append(out, iamtypes.Policy{Arn: aws.String(p.arn), PolicyName: aws.String(p.name), Path: aws.String(iamPath)})
		}
	}
	return &iam.ListPoliciesOutput{Policies: out}, nil
}

// identity is what f holds of writer id's identity: its user's name and
// keys, and its policy's name and attachments, as created.
func (f *foldingIAM) identity(id string) (user string, keys int, policy string, attachments int32) {
	if u, ok := f.users[strings.ToLower(WriterIdentityName(id))]; ok {
		user, keys = u.name, len(u.keys)
	}
	if p, ok := f.policies[strings.ToLower(WriterIdentityName(id))]; ok {
		policy, attachments = p.name, p.attachments
	}
	return user, keys, policy, attachments
}

// TestScuttleWriterIAM_ACaseVariantOfAWriterIDRevokesNothing pins #2711.
// SanitizeWriterID keeps case, so nas1 and NAS1 are two writers, with two
// writers/<id>/ prefixes, but IAM names ignore case: scuttle of NAS1 found
// nas1's user, deleted its access key and the user, and detached its
// policy, which was then orphaned, since the own-policy checks compare case
// exactly. Scuttle now reads the user first (iam:GetUser) and refuses,
// before deleting anything, unless IAM's stored name is the writer's byte
// for byte, naming the writer the user belongs to. The writer's own
// scuttle still revokes it whole.
func TestScuttleWriterIAM_ACaseVariantOfAWriterIDRevokesNothing(t *testing.T) {
	ctx := context.Background()
	f := newFoldingIAM()
	_, err := MintWriter(ctx, f, "nas1", `{"Version":"2012-10-17"}`)
	require.NoError(t, err)

	err = ScuttleWriterIAM(ctx, f, "NAS1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `writer "nas1"`, "it names the writer the user belongs to")
	assert.Contains(t, err.Error(), "cargoship-writer-nas1")
	assert.Contains(t, err.Error(), "none of it was deleted")
	user, keys, policy, attachments := f.identity("nas1")
	assert.Equal(t, "cargoship-writer-nas1", user, "nas1's user is kept")
	assert.Equal(t, 1, keys, "and its access key")
	assert.Equal(t, "cargoship-writer-nas1", policy, "and its policy")
	assert.Equal(t, int32(1), attachments, "still attached to it")

	require.NoError(t, ScuttleWriterIAM(ctx, f, "nas1"))
	user, _, policy, _ = f.identity("nas1")
	assert.Empty(t, user, "nas1's own scuttle deletes its user")
	assert.Empty(t, policy, "and its policy, which no case variant orphaned")
	_, err = MintWriter(ctx, f, "nas1", `{"Version":"2012-10-17"}`)
	assert.NoError(t, err, "so nas1 can be minted again")
}

// TestScuttleWriterIAM_NeedsGetUser: scuttle reads the user before it
// deletes anything (#2711), so a role that can't is refused with nothing
// deleted, and told which permission it needs.
func TestScuttleWriterIAM_NeedsGetUser(t *testing.T) {
	ctx := context.Background()
	f := newFoldingIAM()
	_, err := MintWriter(ctx, f, "nas1", `{"Version":"2012-10-17"}`)
	require.NoError(t, err)
	f.getUserErr = iamAPIErr("AccessDenied")
	err = ScuttleWriterIAM(ctx, f, "nas1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "iam:GetUser")
	assert.Contains(t, err.Error(), "nothing was deleted")
	user, keys, policy, _ := f.identity("nas1")
	assert.Equal(t, "cargoship-writer-nas1", user)
	assert.Equal(t, 1, keys)
	assert.Equal(t, "cargoship-writer-nas1", policy)
}

// TestScuttleWriterIAM_AGoneUserStillDeletesItsPolicy: a user that is gone
// isn't another writer's, so the scuttle goes on to delete the writer's own
// policy, as #1029 has it, and stays a no-op when that is gone too.
func TestScuttleWriterIAM_AGoneUserStillDeletesItsPolicy(t *testing.T) {
	ctx := context.Background()
	f := newFoldingIAM()
	_, err := f.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String(WriterIdentityName("nas1")),
		Path: aws.String(iamPath)})
	require.NoError(t, err)
	require.NoError(t, ScuttleWriterIAM(ctx, f, "nas1"))
	_, _, policy, _ := f.identity("nas1")
	assert.Empty(t, policy, "the policy a failed mint left is deleted")
	require.NoError(t, ScuttleWriterIAM(ctx, f, "nas1"), "and a second scuttle is a no-op")
}

// TestMintWriter_ACaseVariantOfAWriterIDNamesTheExistingWriter pins #2711's
// mint half. A mint of NAS1 beside nas1 was refused with "scuttle the
// existing writer first", which invited the scuttle that revoked nas1. The
// refusal now names the writer that holds the name and advises another
// writer id, not a scuttle. A mint of the same id again still advises one.
func TestMintWriter_ACaseVariantOfAWriterIDNamesTheExistingWriter(t *testing.T) {
	ctx := context.Background()
	f := newFoldingIAM()
	_, err := MintWriter(ctx, f, "nas1", `{"Version":"2012-10-17"}`)
	require.NoError(t, err)

	_, err = MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `writer "nas1"`)
	assert.Contains(t, err.Error(), "--writer-id")
	assert.NotContains(t, err.Error(), "scuttle")

	_, err = MintWriter(ctx, f, "nas1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scuttle the existing writer first", "the same writer again")

	// nas1's policy gone, its user kept, as a scuttle that stopped part way
	// left them: NAS1's policy is created, then its user collides. The
	// policy it created is deleted, so nothing is orphaned.
	u, err := f.user(WriterIdentityName("nas1"))
	require.NoError(t, err)
	for _, arn := range u.attached {
		_, err := f.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{UserName: aws.String(u.name), PolicyArn: aws.String(arn)})
		require.NoError(t, err)
		_, err = f.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)})
		require.NoError(t, err)
	}
	_, err = MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `writer "nas1"`)
	assert.NotContains(t, err.Error(), "scuttle")
	assert.Empty(t, f.policies, "the policy the mint created for NAS1 is deleted")
	user, keys, _, _ := f.identity("nas1")
	assert.Equal(t, "cargoship-writer-nas1", user, "nas1's user is kept")
	assert.Equal(t, 1, keys)
}

// orphanedCaseVariant is IAM holding writer nas1's user, whose policy is
// gone, and a policy named for writer NAS1 that an earlier mint of NAS1
// created before it found that user, held by holders principals.
func orphanedCaseVariant(holders int32) (*foldingIAM, *foldedPolicy) {
	f := newFoldingIAM()
	f.users["cargoship-writer-nas1"] = &foldedUser{name: "cargoship-writer-nas1", keys: []string{"AKIANAS1"}}
	p := &foldedPolicy{name: "cargoship-writer-NAS1", arn: "arn:aws:iam::123456789012:policy/cargoship/cargoship-writer-NAS1",
		attachments: holders}
	f.policies[strings.ToLower(p.name)] = p
	return f, p
}

// TestMintWriter_APolicyOfItsNameBesideACaseVariantsUserIsNotAScuttle pins
// #2730's review. A policy named for writer NAS1 exactly, beside writer
// nas1's user, was answered with "already exists — scuttle the existing
// writer first", and NAS1's scuttle refuses nas1's user (#2711): a loop
// with no way out. The mint now names nas1 and deletes the policy when no
// principal holds it, which only an earlier mint of NAS1 can have left. One
// a principal holds is left, and the error says how to delete it.
func TestMintWriter_APolicyOfItsNameBesideACaseVariantsUserIsNotAScuttle(t *testing.T) {
	ctx := context.Background()
	f, orphan := orphanedCaseVariant(0)
	_, err := MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	var cv *CaseVariantError
	require.ErrorAs(t, err, &cv)
	assert.Equal(t, "nas1", cv.Owner())
	assert.Contains(t, err.Error(), `writer "nas1"`)
	assert.Contains(t, err.Error(), "deleted policy "+orphan.arn)
	assert.NotContains(t, err.Error(), "scuttle")
	assert.Empty(t, f.policies, "the policy no principal held is deleted")
	user, keys, _, _ := f.identity("nas1")
	assert.Equal(t, "cargoship-writer-nas1", user, "nas1's user is kept")
	assert.Equal(t, 1, keys)

	f, orphan = orphanedCaseVariant(1)
	_, err = MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `writer "nas1"`)
	assert.Contains(t, err.Error(), "1 principal(s) hold it")
	assert.Contains(t, err.Error(), "aws iam delete-policy --policy-arn "+orphan.arn)
	assert.NotContains(t, err.Error(), "scuttle the existing writer")
	assert.Len(t, f.policies, 1, "a policy a principal holds is left")

	// Without that user, the policy is this writer's own leftover (#1029),
	// which its scuttle deletes.
	f, _ = orphanedCaseVariant(0)
	delete(f.users, "cargoship-writer-nas1")
	_, err = MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scuttle the existing writer first")
	require.NoError(t, ScuttleWriterIAM(ctx, f, "NAS1"))
	assert.Empty(t, f.policies)
}

// TestMintWriter_AUserItCantReadIsNotTakenForNone pins #2730's review
// round 2. storedUserName dropped GetUser's error, AccessDenied included,
// for a role without iam:GetUser, so a mint of NAS1 beside writer nas1 took
// the user it couldn't read for none of another writer's: it advised the
// scuttle that refuses that user, and left behind the policy it had just
// created. It now refuses naming iam:GetUser, and deletes that policy.
func TestMintWriter_AUserItCantReadIsNotTakenForNone(t *testing.T) {
	ctx := context.Background()

	// The user collides after the mint created its policy.
	f := newFoldingIAM()
	f.users["cargoship-writer-nas1"] = &foldedUser{name: "cargoship-writer-nas1", keys: []string{"AKIANAS1"}}
	f.getUserErr = iamAPIErr("AccessDenied")
	_, err := MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "iam:GetUser")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.NotContains(t, err.Error(), "scuttle the existing writer")
	assert.Contains(t, err.Error(), "It deleted policy")
	assert.Empty(t, f.policies, "the policy the mint created is deleted")
	assert.Len(t, f.users, 1, "nas1's user is kept")

	// A policy of the writer's own name exists, beside a user it can't read.
	f, _ = orphanedCaseVariant(0)
	f.getUserErr = iamAPIErr("AccessDenied")
	_, err = MintWriter(ctx, f, "NAS1", `{"Version":"2012-10-17"}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "iam:GetUser")
	assert.NotContains(t, err.Error(), "scuttle the existing writer")
	assert.Len(t, f.policies, 1, "a policy it can't tell the owner of is left")
}

// TestScuttleWriterIAM_ACaseVariantNamesAPolicyOfItsOwnName pins #3171's
// review. The scuttle no longer deletes a policy of the writer's own name
// that a mint before v0.55.0 left beside another writer's user, but it
// still names it, with the commands to check and delete it, as the docs
// tell the operator to; held or not, it is left, and nas1's identity is
// kept.
func TestScuttleWriterIAM_ACaseVariantNamesAPolicyOfItsOwnName(t *testing.T) {
	ctx := context.Background()
	for _, holders := range []int32{0, 1} {
		f, orphan := orphanedCaseVariant(holders)
		err := ScuttleWriterIAM(ctx, f, "NAS1")
		var cv *CaseVariantError
		require.ErrorAs(t, err, &cv)
		assert.True(t, cv.Scuttle)
		assert.Empty(t, cv.Deleted, "nothing is deleted")
		assert.Equal(t, orphan.arn, cv.LeftARN)
		assert.Contains(t, err.Error(), "aws iam delete-policy --policy-arn "+orphan.arn)
		assert.Contains(t, err.Error(), "aws iam list-entities-for-policy --policy-arn "+orphan.arn)
		assert.Len(t, f.policies, 1, "the policy is left")
		user, keys, _, _ := f.identity("nas1")
		assert.Equal(t, "cargoship-writer-nas1", user, "nas1's user is kept")
		assert.Equal(t, 1, keys, "and its access key")
	}

	f := newFoldingIAM()
	f.users["cargoship-writer-nas1"] = &foldedUser{name: "cargoship-writer-nas1", keys: []string{"AKIANAS1"}}
	err := ScuttleWriterIAM(ctx, f, "NAS1")
	var cv *CaseVariantError
	require.ErrorAs(t, err, &cv)
	assert.Nil(t, cv.Left, "no policy of NAS1's name, none named")
	assert.NotContains(t, err.Error(), "delete-policy")
}
