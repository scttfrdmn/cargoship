package fleet

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

// fakeIAMVersions is fakeIAM with the managed policy's versions: DeletePolicy
// fails with DeleteConflict, as IAM's does, while a non-default version is
// left.
type fakeIAMVersions struct {
	fakeIAM
	versions        []iamtypes.PolicyVersion
	deletedVersions []string
}

func (f *fakeIAMVersions) ListPolicyVersions(_ context.Context, in *iam.ListPolicyVersionsInput, _ ...func(*iam.Options)) (*iam.ListPolicyVersionsOutput, error) {
	f.calls = append(f.calls, "ListPolicyVersions:"+aws.ToString(in.PolicyArn))
	return &iam.ListPolicyVersionsOutput{Versions: f.versions}, nil
}

func (f *fakeIAMVersions) DeletePolicyVersion(_ context.Context, in *iam.DeletePolicyVersionInput, _ ...func(*iam.Options)) (*iam.DeletePolicyVersionOutput, error) {
	id := aws.ToString(in.VersionId)
	for i, v := range f.versions {
		if aws.ToString(v.VersionId) != id {
			continue
		}
		if v.IsDefaultVersion {
			return nil, iamAPIErr("DeleteConflict") // IAM refuses to delete the default version
		}
		f.versions = append(f.versions[:i], f.versions[i+1:]...)
		f.deletedVersions = append(f.deletedVersions, id)
		return &iam.DeletePolicyVersionOutput{}, nil
	}
	return nil, iamAPIErr("NoSuchEntity")
}

func (f *fakeIAMVersions) DeletePolicy(ctx context.Context, in *iam.DeletePolicyInput, opts ...func(*iam.Options)) (*iam.DeletePolicyOutput, error) {
	for _, v := range f.versions {
		if !v.IsDefaultVersion {
			return nil, iamAPIErr("DeleteConflict") // "Cannot delete a policy with non-default versions"
		}
	}
	return f.fakeIAM.DeletePolicy(ctx, in, opts...)
}

// TestScuttleWriterIAM_DeletesNonDefaultPolicyVersions pins #1613 (item 3).
// The docs tell an operator to give a writer a narrower policy with
// create-policy-version --set-as-default (#1561), which leaves the old
// version behind as a non-default one. IAM refuses DeletePolicy while one
// exists, so scuttle exited 1 before --purge-data, every re-run failed the
// same way, and `init --mint` then refused with "policy exists". It now
// deletes the non-default versions first, and only those.
func TestScuttleWriterIAM_DeletesNonDefaultPolicyVersions(t *testing.T) {
	const arn = "arn:aws:iam::123456789012:policy/cargoship/cargoship-writer-w1"
	for name, attached := range map[string]bool{"user holds the policy": true, "user already gone": false} {
		t.Run(name, func(t *testing.T) {
			f := &fakeIAMVersions{versions: []iamtypes.PolicyVersion{
				{VersionId: aws.String("v1")},
				{VersionId: aws.String("v2"), IsDefaultVersion: true},
				{VersionId: aws.String("v3")},
			}}
			if attached {
				f.attachedPolicies = []iamtypes.AttachedPolicy{{PolicyName: aws.String("cargoship-writer-w1"), PolicyArn: aws.String(arn)}}
			} else {
				f.listKeysErr = iamAPIErr("NoSuchEntity")
				f.localPolicies = []iamtypes.Policy{{PolicyName: aws.String("cargoship-writer-w1"), Path: aws.String("/cargoship/"), Arn: aws.String(arn)}}
			}
			if err := ScuttleWriterIAM(context.Background(), f, "w1"); err != nil {
				t.Fatalf("ScuttleWriterIAM: %v", err)
			}
			if len(f.deletedPolicies) != 1 || f.deletedPolicies[0] != arn {
				t.Errorf("deleted policies = %v, want [%s]", f.deletedPolicies, arn)
			}
			if got := f.deletedVersions; len(got) != 2 || got[0] != "v1" || got[1] != "v3" {
				t.Errorf("deleted versions = %v, want the non-default ones, [v1 v3]", got)
			}
		})
	}
}
