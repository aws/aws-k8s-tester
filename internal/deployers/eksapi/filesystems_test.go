package eksapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/assert"
)

// fakeFileSystemService keeps file systems and mount targets in memory.
// Deleted mount targets disappear immediately.
type fakeFileSystemService struct {
	mountTargets           []mountTarget
	accessPoints           map[string][]string
	fileSystems            []string
	deleteMountTargetError error
}

func (f *fakeFileSystemService) name() string {
	return "fake"
}

func (f *fakeFileSystemService) mountTargetsInVPC(_ context.Context, vpcID string) ([]mountTarget, error) {
	var mts []mountTarget
	for _, mt := range f.mountTargets {
		if mt.vpcID == vpcID {
			mts = append(mts, mt)
		}
	}
	return mts, nil
}

func (f *fakeFileSystemService) fileSystemMountTargets(_ context.Context, fileSystemID string) ([]mountTarget, error) {
	var mts []mountTarget
	for _, mt := range f.mountTargets {
		if mt.fileSystemID == fileSystemID {
			mts = append(mts, mt)
		}
	}
	return mts, nil
}

func (f *fakeFileSystemService) deleteMountTarget(_ context.Context, mountTargetID string) error {
	if f.deleteMountTargetError != nil {
		return f.deleteMountTargetError
	}
	var mts []mountTarget
	for _, mt := range f.mountTargets {
		if mt.id != mountTargetID {
			mts = append(mts, mt)
		}
	}
	f.mountTargets = mts
	return nil
}

func (f *fakeFileSystemService) deleteAccessPoints(_ context.Context, fileSystemID string) error {
	delete(f.accessPoints, fileSystemID)
	return nil
}

func (f *fakeFileSystemService) deleteFileSystem(_ context.Context, fileSystemID string) error {
	var fileSystems []string
	for _, fs := range f.fileSystems {
		if fs != fileSystemID {
			fileSystems = append(fileSystems, fs)
		}
	}
	f.fileSystems = fileSystems
	return nil
}

func Test_deleteFileSystemsInVPC(t *testing.T) {
	svc := &fakeFileSystemService{
		mountTargets: []mountTarget{
			{id: "fsmt-1", fileSystemID: "fs-only-ours", vpcID: "vpc-ours"},
			{id: "fsmt-2", fileSystemID: "fs-only-ours", vpcID: "vpc-ours"},
			{id: "fsmt-3", fileSystemID: "fs-shared", vpcID: "vpc-ours"},
			{id: "fsmt-4", fileSystemID: "fs-shared", vpcID: "vpc-other"},
			{id: "fsmt-5", fileSystemID: "fs-other", vpcID: "vpc-other"},
		},
		accessPoints: map[string][]string{
			"fs-only-ours": {"fsap-1"},
			"fs-shared":    {"fsap-2"},
		},
		fileSystems: []string{"fs-only-ours", "fs-shared", "fs-other"},
	}
	err := deleteFileSystemsInVPC(context.Background(), svc, "vpc-ours", time.Millisecond, time.Second)
	assert.NoError(t, err)
	assert.Equal(t, []mountTarget{
		{id: "fsmt-4", fileSystemID: "fs-shared", vpcID: "vpc-other"},
		{id: "fsmt-5", fileSystemID: "fs-other", vpcID: "vpc-other"},
	}, svc.mountTargets)
	assert.Equal(t, map[string][]string{"fs-shared": {"fsap-2"}}, svc.accessPoints)
	assert.Equal(t, []string{"fs-shared", "fs-other"}, svc.fileSystems)
}

func Test_deleteFileSystemsInVPC_noMountTargets(t *testing.T) {
	svc := &fakeFileSystemService{
		mountTargets: []mountTarget{{id: "fsmt-1", fileSystemID: "fs-other", vpcID: "vpc-other"}},
		fileSystems:  []string{"fs-other", "fs-unmounted"},
	}
	err := deleteFileSystemsInVPC(context.Background(), svc, "vpc-ours", time.Millisecond, time.Second)
	assert.NoError(t, err)
	assert.Len(t, svc.mountTargets, 1)
	assert.Equal(t, []string{"fs-other", "fs-unmounted"}, svc.fileSystems)
}

func Test_deleteFileSystemsInVPC_deleteMountTargetError(t *testing.T) {
	svc := &fakeFileSystemService{
		mountTargets:           []mountTarget{{id: "fsmt-1", fileSystemID: "fs-1", vpcID: "vpc-ours"}},
		fileSystems:            []string{"fs-1"},
		deleteMountTargetError: errors.New("access denied"),
	}
	err := deleteFileSystemsInVPC(context.Background(), svc, "vpc-ours", time.Millisecond, time.Second)
	assert.ErrorContains(t, err, "failed to delete fake mount target fsmt-1: access denied")
	assert.Equal(t, []string{"fs-1"}, svc.fileSystems)
}

func Test_fileSystemServicesFor(t *testing.T) {
	efsENI := ec2types.NetworkInterface{Description: aws.String("EFS mount target for fs-1 (fsmt-1)")}
	s3FilesENI := ec2types.NetworkInterface{Description: aws.String("S3 Files mount target for fs-0b83a3915fd721f2a (fsmt-03716282ed4a1655f)")}
	m := &InfrastructureManager{clients: &awsClients{}}
	names := func(enis ...ec2types.NetworkInterface) []string {
		services, err := m.fileSystemServicesFor(enis)
		assert.NoError(t, err)
		var names []string
		for _, svc := range services {
			names = append(names, svc.name())
		}
		return names
	}
	assert.Equal(t, []string{"EFS"}, names(efsENI))
	assert.Equal(t, []string{"S3 Files"}, names(s3FilesENI))
	assert.Equal(t, []string{"EFS", "S3 Files"}, names(efsENI, s3FilesENI))
	assert.Empty(t, names())
}

// S3 Files ListMountTargets requires a file system or access point ID, so the
// S3 Files service must be scoped to the file systems named by the VPC's ENIs.
func Test_fileSystemServicesFor_s3FilesFileSystemIDs(t *testing.T) {
	m := &InfrastructureManager{clients: &awsClients{}}
	services, err := m.fileSystemServicesFor([]ec2types.NetworkInterface{
		{Description: aws.String("S3 Files mount target for fs-0b83a3915fd721f2a (fsmt-03716282ed4a1655f)")},
		{Description: aws.String("S3 Files mount target for fs-0b83a3915fd721f2a (fsmt-0f381b59992efed8b)")},
		{Description: aws.String("S3 Files mount target for fs-0549cbb40f97f1a64 (fsmt-01a0fa54f721c6e96)")},
		{Description: aws.String("EFS mount target for fs-0005dc81529f8da3c (fsmt-07be8c66f3febf041)")},
	})
	assert.NoError(t, err)
	if assert.Len(t, services, 2) {
		s3Files, ok := services[1].(*s3FilesService)
		if assert.True(t, ok) {
			assert.Equal(t, []string{"fs-0b83a3915fd721f2a", "fs-0549cbb40f97f1a64"}, s3Files.fileSystemIDs)
		}
	}
}

func Test_fileSystemServicesFor_unparseableS3FilesDescription(t *testing.T) {
	m := &InfrastructureManager{clients: &awsClients{}}
	_, err := m.fileSystemServicesFor([]ec2types.NetworkInterface{
		{NetworkInterfaceId: aws.String("eni-1"), Description: aws.String("S3 Files mount target")},
	})
	assert.ErrorContains(t, err, "eni-1")
}
