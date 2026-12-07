package eksapi

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/assert"
)

func Test_leakedSecurityGroups(t *testing.T) {
	groups := []ec2types.SecurityGroup{
		{GroupId: aws.String("sg-default"), GroupName: aws.String("default")},
		{
			GroupId:   aws.String("sg-stack"),
			GroupName: aws.String("kubetest2-eksapi-x-ControlPlaneSecurityGroup"),
			Tags:      []ec2types.Tag{{Key: aws.String("aws:cloudformation:stack-name"), Value: aws.String("kubetest2-eksapi-x")}},
		},
		{GroupId: aws.String("sg-test"), GroupName: aws.String("e2e-efs-nfs")},
		{
			GroupId:   aws.String("sg-tagged"),
			GroupName: aws.String("e2e-other"),
			Tags:      []ec2types.Tag{{Key: aws.String("purpose"), Value: aws.String("test")}},
		},
	}
	assert.Equal(t, []string{"sg-test", "sg-tagged"}, leakedSecurityGroupIDs(groups))
	assert.Empty(t, leakedSecurityGroupIDs(groups[:2]))
}

func Test_referencingPermissions(t *testing.T) {
	permissions := []ec2types.IpPermission{
		{
			IpProtocol:       aws.String("tcp"),
			FromPort:         aws.Int32(2049),
			ToPort:           aws.Int32(2049),
			UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String("sg-a")}, {GroupId: aws.String("sg-elsewhere")}},
		},
		{
			IpProtocol: aws.String("tcp"),
			FromPort:   aws.Int32(443),
			ToPort:     aws.Int32(443),
			IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("10.0.0.0/16")}},
		},
	}
	assert.Equal(t, []ec2types.IpPermission{
		{
			IpProtocol:       aws.String("tcp"),
			FromPort:         aws.Int32(2049),
			ToPort:           aws.Int32(2049),
			UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String("sg-a")}},
		},
	}, referencingPermissions(permissions, []string{"sg-a", "sg-b"}))
	assert.Empty(t, referencingPermissions(permissions, []string{"sg-b"}))
}
