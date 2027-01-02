package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	smithy "github.com/aws/smithy-go"
)

// iamNamePrefix is the fixed prefix for the IAM user + customer-managed policy that
// back one fleet writer. The writer id is appended; the result must fit IAM's 64-char
// user-name limit, so a writer id longer than maxMintWriterID can't be minted.
const iamNamePrefix = "cargoship-writer-"

// iamPath groups all cargoship-minted identities under one IAM path for easy audit.
const iamPath = "/cargoship/"

// maxMintWriterID is the longest writer id that yields a <=64-char IAM user name.
const maxMintWriterID = 64 - len(iamNamePrefix) // 47

// WriterIdentityName is the IAM user + policy name for a writer (cargoship-writer-<id>).
func WriterIdentityName(writerID string) string { return iamNamePrefix + writerID }

// IAMWriterAPI is the minimal IAM surface for minting and scuttling a fleet writer's
// identity; *iam.Client satisfies it. Narrow so tests can fake it.
type IAMWriterAPI interface {
	CreatePolicy(ctx context.Context, in *iam.CreatePolicyInput, optFns ...func(*iam.Options)) (*iam.CreatePolicyOutput, error)
	CreateUser(ctx context.Context, in *iam.CreateUserInput, optFns ...func(*iam.Options)) (*iam.CreateUserOutput, error)
	AttachUserPolicy(ctx context.Context, in *iam.AttachUserPolicyInput, optFns ...func(*iam.Options)) (*iam.AttachUserPolicyOutput, error)
	CreateAccessKey(ctx context.Context, in *iam.CreateAccessKeyInput, optFns ...func(*iam.Options)) (*iam.CreateAccessKeyOutput, error)
	ListAccessKeys(ctx context.Context, in *iam.ListAccessKeysInput, optFns ...func(*iam.Options)) (*iam.ListAccessKeysOutput, error)
	DeleteAccessKey(ctx context.Context, in *iam.DeleteAccessKeyInput, optFns ...func(*iam.Options)) (*iam.DeleteAccessKeyOutput, error)
	ListAttachedUserPolicies(ctx context.Context, in *iam.ListAttachedUserPoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedUserPoliciesOutput, error)
	DetachUserPolicy(ctx context.Context, in *iam.DetachUserPolicyInput, optFns ...func(*iam.Options)) (*iam.DetachUserPolicyOutput, error)
	DeletePolicy(ctx context.Context, in *iam.DeletePolicyInput, optFns ...func(*iam.Options)) (*iam.DeletePolicyOutput, error)
	GetPolicy(ctx context.Context, in *iam.GetPolicyInput, optFns ...func(*iam.Options)) (*iam.GetPolicyOutput, error)
	ListPolicyVersions(ctx context.Context, in *iam.ListPolicyVersionsInput, optFns ...func(*iam.Options)) (*iam.ListPolicyVersionsOutput, error)
	DeletePolicyVersion(ctx context.Context, in *iam.DeletePolicyVersionInput, optFns ...func(*iam.Options)) (*iam.DeletePolicyVersionOutput, error)
	DeleteUser(ctx context.Context, in *iam.DeleteUserInput, optFns ...func(*iam.Options)) (*iam.DeleteUserOutput, error)
	ListPolicies(ctx context.Context, in *iam.ListPoliciesInput, optFns ...func(*iam.Options)) (*iam.ListPoliciesOutput, error)
	// GetUser reads the user's name as IAM stores it (#2711).
	GetUser(ctx context.Context, in *iam.GetUserInput, optFns ...func(*iam.Options)) (*iam.GetUserOutput, error)
}

// MintResult is a freshly-minted writer identity. SecretAccessKey is returned exactly
// once by AWS (at creation) — the caller must persist it immediately.
type MintResult struct {
	UserName        string
	PolicyARN       string
	AccessKeyID     string
	SecretAccessKey string
}

// MintWriter provisions a write-only IAM identity for a fleet writer: a
// customer-managed policy (policyDoc, from WriterIAMPolicy) attached to a new user,
// plus an access key. It fails closed — if the user or policy already exists it errors
// rather than clobbering, so an existing writer is never silently re-keyed. On a
// mid-sequence failure the partial identity can be removed with ScuttleWriterIAM.
func MintWriter(ctx context.Context, api IAMWriterAPI, writerID, policyDoc string) (*MintResult, error) {
	if writerID == "" {
		return nil, errors.New("writer id is required to mint an identity")
	}
	if len(writerID) > maxMintWriterID {
		return nil, fmt.Errorf("writer id %q is too long to mint (max %d chars so the IAM user name fits 64)", writerID, maxMintWriterID)
	}
	name := WriterIdentityName(writerID)

	pol, err := api.CreatePolicy(ctx, &iam.CreatePolicyInput{
		PolicyName:     aws.String(name),
		Path:           aws.String(iamPath),
		PolicyDocument: aws.String(policyDoc),
		Description:    aws.String("Write-only CargoShip fleet writer " + writerID + " (cargoship ghostship)"),
	})
	if err != nil {
		if isEntityAlreadyExists(err) {
			// #2711: IAM policy names ignore case, so it may be another
			// writer's, whose id differs only in case.
			stored, ok, rerr := storedPolicyName(ctx, api, name)
			switch {
			case rerr != nil:
				return nil, unreadOwnerError(name, writerID, "policy "+name+" already exists", rerr)
			case ok && stored != name:
				return nil, &CaseVariantError{WriterID: writerID, Entity: "policy", Stored: stored}
			}
			// #2730 review: the policy is this writer's, by its exact name,
			// but the user may be another writer's, whose id differs only
			// in case: a mint before #2711 created the policy, then found
			// that user, and left the policy. Its scuttle refuses that
			// user, so the advice to scuttle led nowhere. The policy no
			// principal holds is deleted; one that one holds is named.
			user, ok, rerr := storedUserName(ctx, api, name)
			switch {
			case rerr != nil:
				return nil, unreadOwnerError(name, writerID, "policy "+name+" already exists", rerr)
			case ok && user != name:
				cv := &CaseVariantError{WriterID: writerID, Entity: "user", Stored: user}
				cv.Deleted, cv.LeftARN, cv.Left = deleteOrphanedPolicy(ctx, api, name)
				return nil, cv
			}
			return nil, fmt.Errorf("policy %s already exists — scuttle the existing writer first, or use a different --writer-id", name)
		}
		return nil, fmt.Errorf("create policy %s: %w", name, err)
	}
	policyARN := aws.ToString(pol.Policy.Arn)

	if _, err := api.CreateUser(ctx, &iam.CreateUserInput{
		UserName: aws.String(name),
		Path:     aws.String(iamPath),
	}); err != nil {
		if isEntityAlreadyExists(err) {
			// #2711: the user may be another writer's, so the policy this
			// mint just created would be left for no one: neither writer's
			// scuttle deletes it. #2730 review round 2: so is it when the
			// user can't be read, as without iam:GetUser.
			stored, ok, rerr := storedUserName(ctx, api, name)
			switch {
			case rerr != nil:
				uerr := unreadOwnerError(name, writerID, "user "+name+" already exists", rerr)
				if derr := deleteCreatedPolicy(ctx, api, policyARN); derr != nil {
					return nil, fmt.Errorf("%w. %w", uerr, derr)
				}
				return nil, fmt.Errorf("%w. It deleted policy %s, which it had just created", uerr, policyARN)
			case ok && stored != name:
				cv := &CaseVariantError{WriterID: writerID, Entity: "user", Stored: stored}
				if derr := deleteCreatedPolicy(ctx, api, policyARN); derr != nil {
					cv.LeftARN, cv.Left = policyARN, derr
				}
				return nil, cv
			}
			return nil, fmt.Errorf("user %s already exists — scuttle the existing writer first, or use a different --writer-id", name)
		}
		return nil, fmt.Errorf("create user %s: %w", name, err)
	}

	if _, err := api.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{
		UserName:  aws.String(name),
		PolicyArn: aws.String(policyARN),
	}); err != nil {
		return nil, fmt.Errorf("attach policy to %s: %w", name, err)
	}

	key, err := api.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(name)})
	if err != nil {
		return nil, fmt.Errorf("create access key for %s: %w", name, err)
	}
	return &MintResult{
		UserName:        name,
		PolicyARN:       policyARN,
		AccessKeyID:     aws.ToString(key.AccessKey.AccessKeyId),
		SecretAccessKey: aws.ToString(key.AccessKey.SecretAccessKey),
	}, nil
}

// ScuttleWriterIAM revokes a minted writer identity: deletes its access keys, detaches
// its policies, deletes the user, then deletes the cargoship-managed policy. It is
// idempotent — a missing user (already scuttled) is not an error. It only DELETES the
// policy cargoship created for this writer; any other attached policy is detached but
// left intact.
//
// The policy is deleted even when the user is missing or doesn't hold it (#1029): a
// --mint that created the policy and then failed at CreateUser or AttachUserPolicy
// left it behind, and every later mint stopped at "policy already exists".
//
// #2711: IAM user and policy names ignore case, and writer ids don't (nas1
// and NAS1 are two writers), so the user IAM finds may be another writer's.
// Before it deletes anything, scuttle reads the user (iam:GetUser) and
// refuses, with a *CaseVariantError, unless IAM stores its name as
// cargoship-writer-<id> byte for byte. A scuttle of NAS1 deleted nas1's
// access key and user and detached its policy, which neither writer's
// scuttle then found. It deletes nothing then. #3171: that includes a
// policy of the writer's own name beside that user, which a mint before
// v0.55.0 (#2711) could leave there, and which the scuttle deleted when no
// principal held it. It still looks the policy up, read-only, and the
// error names it, with the commands to check and delete it
// (CaseVariantError.Left, #2730 review round 2).
func ScuttleWriterIAM(ctx context.Context, api IAMWriterAPI, writerID string) error {
	if writerID == "" {
		return errors.New("writer id is required")
	}
	name := WriterIdentityName(writerID)

	u, err := api.GetUser(ctx, &iam.GetUserInput{UserName: aws.String(name)})
	switch {
	case err == nil && u != nil && u.User != nil:
		if stored := aws.ToString(u.User.UserName); stored != name {
			cv := &CaseVariantError{WriterID: writerID, Entity: "user", Stored: stored, Scuttle: true}
			cv.LeftARN, cv.Left = leftOwnPolicy(ctx, api, name)
			return cv
		}
	case err == nil:
		return fmt.Errorf("read user %s: IAM returned no user, so scuttle can't tell whose it is; nothing was deleted", name)
	case isNoSuchEntity(err):
		return deleteOwnPolicy(ctx, api, name, "", policyHolders{}) // user already gone; its policy may not be
	default:
		return fmt.Errorf("read user %s: %w; scuttle reads the user before it deletes anything, to check that it is "+
			"writer %q's and not that of a writer whose id differs only in case (#2711), so the operator role needs "+
			"iam:GetUser; nothing was deleted", name, err, writerID)
	}

	keys, err := api.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String(name)})
	if err != nil {
		if isNoSuchEntity(err) {
			return deleteOwnPolicy(ctx, api, name, "", policyHolders{}) // user already gone; its policy may not be
		}
		return fmt.Errorf("list access keys for %s: %w", name, err)
	}
	for _, k := range keys.AccessKeyMetadata {
		if _, err := api.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
			UserName: aws.String(name), AccessKeyId: k.AccessKeyId,
		}); err != nil {
			return fmt.Errorf("delete access key %s: %w", aws.ToString(k.AccessKeyId), err)
		}
	}

	attached, err := api.ListAttachedUserPolicies(ctx, &iam.ListAttachedUserPoliciesInput{UserName: aws.String(name)})
	if err != nil {
		return fmt.Errorf("list attached policies for %s: %w", name, err)
	}
	var ownPolicyARN string
	for _, p := range attached.AttachedPolicies {
		// Only the policy cargoship created for this writer is a delete candidate.
		if arn := aws.ToString(p.PolicyArn); aws.ToString(p.PolicyName) == name || strings.HasSuffix(arn, iamPath+name) {
			ownPolicyARN = arn
		}
	}
	var holders policyHolders
	if ownPolicyARN != "" {
		// #1704: read while the user still holds the policy, as IAM's
		// count can lag a detach.
		holders = otherPolicyHolders(ctx, api, ownPolicyARN, true)
	}
	for _, p := range attached.AttachedPolicies {
		if _, err := api.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{
			UserName: aws.String(name), PolicyArn: p.PolicyArn,
		}); err != nil {
			return fmt.Errorf("detach policy %s: %w", aws.ToString(p.PolicyArn), err)
		}
	}

	if _, err := api.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String(name)}); err != nil {
		if !isNoSuchEntity(err) {
			return fmt.Errorf("delete user %s: %w", name, err)
		}
	}

	return deleteOwnPolicy(ctx, api, name, ownPolicyARN, holders)
}

// policyHolders is what GetPolicy said of who else holds a writer's policy
// (#1704).
type policyHolders struct {
	// others is how many principals other than the writer's user hold it.
	others int32
	// unknown is GetPolicy's error, when it failed, so others isn't known.
	unknown error
}

// otherPolicyHolders reads how many principals other than the writer's user
// hold the policy arn, from GetPolicy's AttachmentCount; held says whether
// the user holds it, so is in the count. A failed GetPolicy doesn't stop the
// scuttle, which revokes the writer either way: it is recorded, and a
// DeleteConflict then names it. A policy that is gone has no holders.
func otherPolicyHolders(ctx context.Context, api IAMWriterAPI, arn string, held bool) policyHolders {
	out, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
	switch {
	case err == nil:
	case isNoSuchEntity(err):
		return policyHolders{}
	default:
		return policyHolders{unknown: fmt.Errorf("get policy %s: %w", arn, err)}
	}
	if out.Policy == nil {
		return policyHolders{}
	}
	n := aws.ToInt32(out.Policy.AttachmentCount)
	if held {
		n--
	}
	return policyHolders{others: max(n, 0)}
}

// deleteOwnPolicy deletes the customer-managed policy cargoship created for the
// writer identity name. arn is its ARN when the caller found it attached to the
// user, and holders who else held it then; otherwise the policy is looked up by
// name under iamPath, and none is not an error.
//
// #1704: a policy another principal holds can't be deleted, so it is left,
// with its versions, and named. Its non-default versions used to be deleted
// first, and DeletePolicy failed all the same.
func deleteOwnPolicy(ctx context.Context, api IAMWriterAPI, name, arn string, holders policyHolders) error {
	if arn == "" {
		found, err := findOwnPolicy(ctx, api, name)
		if err != nil {
			return err
		}
		if found == "" {
			return nil
		}
		arn = found
		holders = otherPolicyHolders(ctx, api, arn, false)
	}
	if holders.others > 0 {
		return fmt.Errorf("delete policy %s: it is still attached to %d other principal(s), so it was left, with its "+
			"versions (the writer's user and its keys are deleted): detach it from them (`aws iam list-entities-for-policy "+
			"--policy-arn %s` lists them) and re-run scuttle", arn, holders.others, arn)
	}
	// #1613 review: scuttle didn't list versions before, so an operator role
	// without iam:ListPolicyVersions scuttled fine. Its refused listing
	// doesn't stop the scuttle, which has deleted the user by now: a policy
	// with only its default version deletes anyway.
	listErr := deletePolicyVersions(ctx, api, arn)
	if listErr != nil && !errors.Is(listErr, errVersionsUnlisted) {
		return listErr
	}
	if _, err := api.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)}); err != nil {
		switch {
		case isNoSuchEntity(err):
		case iamErrCode(err) == "DeleteConflict":
			return deleteConflictError(arn, err, listErr, holders.unknown)
		default:
			return fmt.Errorf("delete policy %s: %w", arn, err)
		}
	}
	return nil
}

// deleteConflictError is DeletePolicy's DeleteConflict on the policy arn. IAM
// returns it for either of two causes, so it names both (#1704): versions
// other than the default left, or another principal that holds the policy.
// listErr and holdersErr are the version listing's and GetPolicy's errors,
// when they failed, which say why scuttle couldn't tell.
func deleteConflictError(arn string, err, listErr, holdersErr error) error {
	why := []string{"it has versions other than the default, which must be deleted first, or it is attached to " +
		"another principal, which must let it go first"}
	if listErr != nil {
		why = append(why, fmt.Sprintf("listing its versions was refused (%v): give the operator role "+
			"iam:ListPolicyVersions and iam:DeletePolicyVersion, or delete them with `aws iam delete-policy-version`", listErr))
	}
	if holdersErr != nil {
		why = append(why, fmt.Sprintf("reading who holds it failed (%v): give the operator role iam:GetPolicy, or "+
			"list them with `aws iam list-entities-for-policy --policy-arn %s` and detach them", holdersErr, arn))
	}
	return fmt.Errorf("delete policy %s: %w: %s; then re-run scuttle", arn, err, strings.Join(why, "; "))
}

// errVersionsUnlisted marks deletePolicyVersions' error when listing the
// policy's versions was refused, before it deleted any.
var errVersionsUnlisted = errors.New("listing the policy's versions was refused")

// deletePolicyVersions deletes every version of the policy arn but the default
// one (#1613). IAM refuses DeletePolicy while a non-default version exists,
// and giving a writer a new policy the documented way, a new default version
// (#1561), leaves the old one behind: scuttle then failed before --purge-data,
// every re-run the same way, and `init --mint` refused with "policy exists".
// A policy that is already gone is not an error.
func deletePolicyVersions(ctx context.Context, api IAMWriterAPI, arn string) error {
	var old []string
	pager := iam.NewListPolicyVersionsPaginator(api, &iam.ListPolicyVersionsInput{PolicyArn: aws.String(arn)})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			if isNoSuchEntity(err) {
				return nil
			}
			if isAccessDenied(err) {
				return fmt.Errorf("%w: list versions of policy %s: %w", errVersionsUnlisted, arn, err)
			}
			return fmt.Errorf("list versions of policy %s: %w", arn, err)
		}
		for _, v := range page.Versions {
			if !v.IsDefaultVersion {
				old = append(old, aws.ToString(v.VersionId))
			}
		}
	}
	for _, id := range old {
		if _, err := api.DeletePolicyVersion(ctx, &iam.DeletePolicyVersionInput{
			PolicyArn: aws.String(arn), VersionId: aws.String(id),
		}); err != nil && !isNoSuchEntity(err) {
			return fmt.Errorf("delete version %s of policy %s: %w", id, arn, err)
		}
	}
	return nil
}

// CaseVariantError is a writer id whose IAM identity name another writer's
// user or policy holds under another case (#2711). SanitizeWriterID keeps
// case, so nas1 and NAS1 are two writers, with two writers/<id>/ prefixes,
// but IAM user and policy names "are not distinguished by case" (the IAM
// API reference, CreateUser and CreatePolicy), so cargoship-writer-NAS1 is
// nas1's user. Mint and scuttle refuse it, having changed nothing.
type CaseVariantError struct {
	WriterID string // the writer id asked for
	Entity   string // "user" or "policy": what IAM holds under the name
	Stored   string // the entity's name as IAM stores it
	// Scuttle is set for a scuttle's refusal, and clear for a mint's.
	Scuttle bool
	// Deleted is the ARN of the policy of the writer's own name that a mint
	// deleted because no principal held it, beside a user that is another
	// writer's (#2730 review): an earlier mint created it and found that
	// user.
	Deleted string
	// Left is why a mint left a policy of the writer's own name, LeftARN,
	// beside a user that is another writer's: the policy it created before
	// the user collided, whose delete failed, or one an earlier mint left
	// that it couldn't prove no principal holds.
	Left    error
	LeftARN string
}

// Owner is the writer id the IAM entity's stored name belongs to.
func (e *CaseVariantError) Owner() string {
	if len(e.Stored) >= len(iamNamePrefix) && strings.EqualFold(e.Stored[:len(iamNamePrefix)], iamNamePrefix) {
		return e.Stored[len(iamNamePrefix):]
	}
	return e.Stored
}

func (e *CaseVariantError) Error() string {
	same := fmt.Sprintf("IAM %s %s is writer %q's, not writer %q's: IAM user and policy names ignore case, and writer "+
		"ids don't, so the two writers' identities would have one name", e.Entity, e.Stored, e.Owner(), e.WriterID)
	if e.Scuttle {
		return same + fmt.Sprintf(". Revoking it would revoke writer %q, so none of it was deleted: writer %q has no "+
			"IAM identity of its own", e.Owner(), e.WriterID) + e.Cleanup()
	}
	return same + fmt.Sprintf(", and writer %q can't be minted beside it. Choose a --writer-id that differs from %q "+
		"in more than case", e.WriterID, e.Owner()) + e.Cleanup()
}

// Cleanup says what became of a policy of the writer's own name beside the
// other writer's user (Deleted, Left), each sentence led by ". ", or "".
func (e *CaseVariantError) Cleanup() string {
	var msg string
	if e.Deleted != "" {
		msg += fmt.Sprintf(". It deleted policy %s, of writer %q's name, which no principal held: an earlier mint "+
			"of writer %q created it and then found that user", e.Deleted, e.WriterID, e.WriterID)
	}
	if e.Left != nil {
		arn := e.LeftARN
		if arn == "" {
			arn = "<the ARN of policy " + iamPath + WriterIdentityName(e.WriterID) + ">"
		}
		msg += fmt.Sprintf(". %v. Writer %q's scuttle refuses that user, so delete the policy yourself, once no "+
			"principal holds it (`aws iam list-entities-for-policy --policy-arn %s`): "+
			"`aws iam delete-policy --policy-arn %s`", e.Left, e.WriterID, arn, arn)
	}
	return msg
}

// deleteOrphanedPolicy deletes the local policy under iamPath named name
// exactly, a writer's own, when no principal holds it (#2730 review), and
// returns its ARN as deleted. When it can't, it returns the ARN, when
// found, as left, with why. IAM refuses to delete a policy a principal
// holds, so its attachment count is read first, to name the reason.
func deleteOrphanedPolicy(ctx context.Context, api IAMWriterAPI, name string) (deleted, left string, err error) {
	arn, err := findOwnPolicy(ctx, api, name)
	switch {
	case err != nil:
		return "", "", fmt.Errorf("policy %s was left: %w", name, err)
	case arn == "":
		return "", "", nil // gone since, or under another path
	}
	h := otherPolicyHolders(ctx, api, arn, false)
	switch {
	case h.unknown != nil:
		return "", arn, fmt.Errorf("policy %s was left: who holds it can't be read (%w)", arn, h.unknown)
	case h.others > 0:
		return "", arn, fmt.Errorf("policy %s was left: %d principal(s) hold it", arn, h.others)
	}
	if verr := deletePolicyVersions(ctx, api, arn); verr != nil && !errors.Is(verr, errVersionsUnlisted) {
		return "", arn, fmt.Errorf("policy %s was left: %w", arn, verr)
	}
	if _, derr := api.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)}); derr != nil && !isNoSuchEntity(derr) {
		return "", arn, fmt.Errorf("policy %s was left: delete it: %w", arn, derr)
	}
	return arn, "", nil
}

// storedUserName returns the name IAM stores for the user it finds under
// name, which may differ from name in case (#2711), and whether it found
// one. err is why it couldn't tell (#2730 review round 2): any GetUser
// error but NoSuchEntity, as AccessDenied without iam:GetUser, and a reply
// with no user.
func storedUserName(ctx context.Context, api IAMWriterAPI, name string) (stored string, ok bool, err error) {
	u, err := api.GetUser(ctx, &iam.GetUserInput{UserName: aws.String(name)})
	switch {
	case isNoSuchEntity(err):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("read user %s: %w", name, err)
	case u == nil || u.User == nil:
		return "", false, fmt.Errorf("read user %s: IAM returned no user", name)
	}
	return aws.ToString(u.User.UserName), true, nil
}

// unreadOwnerError is a mint's refusal of writer writerID when what IAM
// holds under its identity name (what) can't be checked for another
// writer's, because the user can't be read (err, #2730 review round 2). It
// used to be taken for no user, and the mint advised a scuttle, which
// refuses another writer's user too.
func unreadOwnerError(name, writerID, what string, err error) error {
	return fmt.Errorf("%s, and mint can't tell whose: %w. IAM user and policy names ignore case, and writer ids "+
		"don't, so it may be the identity of a writer whose id differs from %q only in case (#2711); mint reads the "+
		"user to tell, so the operator role needs iam:GetUser. Grant it and re-run, or use a --writer-id that differs "+
		"from every existing writer's in more than case", what, err, writerID)
}

// deleteCreatedPolicy deletes policy arn, which a mint has just created
// and attached to no one, or says why it couldn't.
func deleteCreatedPolicy(ctx context.Context, api IAMWriterAPI, arn string) error {
	if _, err := api.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)}); err != nil && !isNoSuchEntity(err) {
		return fmt.Errorf("deleting policy %s, which this mint created, failed: %w", arn, err)
	}
	return nil
}

// storedPolicyName returns the name IAM stores for the local policy under
// iamPath whose name equals name but for case (#2711), and whether it found
// one. When the policies can't be listed, the writer's user names it, as
// mint names the two alike, and err is why that couldn't be read
// (storedUserName).
func storedPolicyName(ctx context.Context, api IAMWriterAPI, name string) (stored string, ok bool, err error) {
	pager := iam.NewListPoliciesPaginator(api, &iam.ListPoliciesInput{
		Scope:      iamtypes.PolicyScopeTypeLocal,
		PathPrefix: aws.String(iamPath),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return storedUserName(ctx, api, name)
		}
		for _, p := range page.Policies {
			if strings.EqualFold(aws.ToString(p.PolicyName), name) {
				return aws.ToString(p.PolicyName), true, nil
			}
		}
	}
	return storedUserName(ctx, api, name)
}

// leftOwnPolicy looks up, without deleting it, the local policy under
// iamPath named name exactly, a writer's own, for a scuttle that leaves it
// (#3171 review): its ARN, when found, as arn, and why it is named as left.
// A lookup that fails is named too, with no ARN.
func leftOwnPolicy(ctx context.Context, api IAMWriterAPI, name string) (arn string, left error) {
	arn, err := findOwnPolicy(ctx, api, name)
	switch {
	case err != nil:
		return "", fmt.Errorf("a policy %s may be left, which scuttle doesn't delete: %w", name, err)
	case arn == "":
		return "", nil
	}
	return arn, fmt.Errorf("policy %s, of this writer's name, was left: scuttle deletes nothing beside another writer's user", arn)
}

// findOwnPolicy returns the ARN of the local policy named name under iamPath, or ""
// if there is none.
func findOwnPolicy(ctx context.Context, api IAMWriterAPI, name string) (string, error) {
	pager := iam.NewListPoliciesPaginator(api, &iam.ListPoliciesInput{
		Scope:      iamtypes.PolicyScopeTypeLocal,
		PathPrefix: aws.String(iamPath),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("look up policy %s: %w", name, err)
		}
		for _, p := range page.Policies {
			if aws.ToString(p.PolicyName) == name {
				return aws.ToString(p.Arn), nil
			}
		}
	}
	return "", nil
}

func iamErrCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

func isEntityAlreadyExists(err error) bool { return iamErrCode(err) == "EntityAlreadyExists" }
func isNoSuchEntity(err error) bool        { return iamErrCode(err) == "NoSuchEntity" }

// isAccessDenied reports whether err is IAM refusing the call for want of a
// permission.
func isAccessDenied(err error) bool {
	c := iamErrCode(err)
	return c == "AccessDenied" || c == "AccessDeniedException"
}
