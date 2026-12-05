package eksapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// cloudFormationStackNameTag is added by CloudFormation to the security groups it creates
const cloudFormationStackNameTag = "aws:cloudformation:stack-name"

// deleteLeakedSecurityGroups deletes the security groups in the infrastructure VPC that
// CloudFormation didn't create, other than the default group, because they block deletion of the VPC.
// These are left behind when a test creates a security group and doesn't clean it up.
// Rules in those groups that reference each other are revoked first, so the groups can be deleted in any order.
// This must run after the network interfaces using the groups are gone.
func (m *InfrastructureManager) deleteLeakedSecurityGroups(infra *Infrastructure) error {
	if infra.vpc == "" {
		return nil
	}
	paginator := ec2.NewDescribeSecurityGroupsPaginator(m.clients.EC2(), &ec2.DescribeSecurityGroupsInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{infra.vpc},
			},
		},
	})
	var groups []ec2types.SecurityGroup
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.TODO())
		if err != nil {
			return fmt.Errorf("failed to describe security groups in VPC %s: %w", infra.vpc, err)
		}
		groups = append(groups, page.SecurityGroups...)
	}
	leakedIDs := leakedSecurityGroupIDs(groups)
	if len(leakedIDs) == 0 {
		return nil
	}
	for _, group := range groups {
		groupID := aws.ToString(group.GroupId)
		if !slices.Contains(leakedIDs, groupID) {
			continue
		}
		if permissions := referencingPermissions(group.IpPermissions, leakedIDs); len(permissions) > 0 {
			if _, err := m.clients.EC2().RevokeSecurityGroupIngress(context.TODO(), &ec2.RevokeSecurityGroupIngressInput{
				GroupId:       group.GroupId,
				IpPermissions: permissions,
			}); err != nil && !isSecurityGroupNotFound(err) {
				return fmt.Errorf("failed to revoke ingress rules of security group %s: %w", groupID, err)
			}
		}
		if permissions := referencingPermissions(group.IpPermissionsEgress, leakedIDs); len(permissions) > 0 {
			if _, err := m.clients.EC2().RevokeSecurityGroupEgress(context.TODO(), &ec2.RevokeSecurityGroupEgressInput{
				GroupId:       group.GroupId,
				IpPermissions: permissions,
			}); err != nil && !isSecurityGroupNotFound(err) {
				return fmt.Errorf("failed to revoke egress rules of security group %s: %w", groupID, err)
			}
		}
	}
	for _, group := range groups {
		groupID := aws.ToString(group.GroupId)
		if !slices.Contains(leakedIDs, groupID) {
			continue
		}
		slog.Info("deleting leaked security group", "securityGroup", groupID, "name", aws.ToString(group.GroupName), "vpc", infra.vpc)
		if _, err := m.clients.EC2().DeleteSecurityGroup(context.TODO(), &ec2.DeleteSecurityGroupInput{
			GroupId: group.GroupId,
		}); err != nil && !isSecurityGroupNotFound(err) {
			return fmt.Errorf("failed to delete security group %s: %w", groupID, err)
		}
		slog.Info("deleted leaked security group", "securityGroup", groupID, "name", aws.ToString(group.GroupName), "vpc", infra.vpc)
	}
	return nil
}

// leakedSecurityGroupIDs returns the IDs of the groups that aren't the VPC's default group
// and weren't created by CloudFormation
func leakedSecurityGroupIDs(groups []ec2types.SecurityGroup) []string {
	var ids []string
	for _, group := range groups {
		if aws.ToString(group.GroupName) == "default" {
			continue
		}
		if slices.ContainsFunc(group.Tags, func(tag ec2types.Tag) bool {
			return aws.ToString(tag.Key) == cloudFormationStackNameTag
		}) {
			continue
		}
		ids = append(ids, aws.ToString(group.GroupId))
	}
	return ids
}

// referencingPermissions returns the parts of the permissions that reference one of the security groups
func referencingPermissions(permissions []ec2types.IpPermission, groupIDs []string) []ec2types.IpPermission {
	var referencing []ec2types.IpPermission
	for _, permission := range permissions {
		var pairs []ec2types.UserIdGroupPair
		for _, pair := range permission.UserIdGroupPairs {
			if slices.Contains(groupIDs, aws.ToString(pair.GroupId)) {
				pairs = append(pairs, pair)
			}
		}
		if len(pairs) == 0 {
			continue
		}
		referencing = append(referencing, ec2types.IpPermission{
			IpProtocol:       permission.IpProtocol,
			FromPort:         permission.FromPort,
			ToPort:           permission.ToPort,
			UserIdGroupPairs: pairs,
		})
	}
	return referencing
}

func isSecurityGroupNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "InvalidGroup.NotFound"
	}
	return false
}
