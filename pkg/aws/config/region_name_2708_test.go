package config

import "testing"

// TestIsRegionName pins #2708, 4: the shape of an AWS Region's name in each
// partition, and of the SDK's pseudo-regions, which a command takes; and
// names it refuses, which the SDK sent on to s3.<name>.amazonaws.com.
func TestIsRegionName(t *testing.T) {
	for _, name := range []string{
		"us-east-1", "us-west-2", "eu-central-2", "ap-southeast-7", "ap-northeast-3", "me-central-1",
		"il-central-1", "mx-central-1", "af-south-1", "ca-west-1", "sa-east-1",
		"us-gov-west-1", "us-gov-east-1", // aws-us-gov
		"cn-north-1", "cn-northwest-1", // aws-cn
		"us-iso-east-1", "us-iso-west-1", "us-isob-east-1", "us-isof-south-1", "eu-isoe-west-1", // ISO
		"eusc-de-east-1", // European Sovereign Cloud
		"fips-us-gov-west-1", "us-gov-west-1-fips", "us-east-1-fips",
		"aws-global", "aws-us-gov-global", "aws-cn-global", "aws-iso-global", "aws-iso-b-global",
		"ap-southeast-12", // a Region AWS may open later
	} {
		if !IsRegionName(name) {
			t.Errorf("IsRegionName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"", "12", "1", "us-east", "useast1", "US-EAST-1", "Us-East-1", " us-east-1", "us-east-1 ", "us_east_1",
		"us-east-1a", "s3.us-east-1", "us-east-1.amazonaws.com", "https://s3.amazonaws.com", "auto", "garage",
		"nyc3", "a-east-1", "us--east-1", "us-east-1-", "-us-east-1", "global",
	} {
		if IsRegionName(name) {
			t.Errorf("IsRegionName(%q) = true, want false", name)
		}
	}
}
