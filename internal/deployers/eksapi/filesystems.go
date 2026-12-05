package eksapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/efs"
	efstypes "github.com/aws/aws-sdk-go-v2/service/efs/types"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	mountTargetDeletionTimeout      = time.Minute * 10
	mountTargetDeletionPollInterval = time.Second * 10

	// EFS and S3 Files mount targets are backed by requester-managed ENIs of this type
	mountTargetNetworkInterfaceType = "efs"
	// S3 Files mount target ENIs have a description like "S3 Files mount target for fs-..."
	s3FilesMountTargetDescriptionPrefix = "S3 Files mount target"
)

// s3FilesFileSystemIDPattern matches the file system ID in an S3 Files mount target ENI description,
// e.g. "S3 Files mount target for fs-0b83a3915fd721f2a (fsmt-03716282ed4a1655f)"
var s3FilesFileSystemIDPattern = regexp.MustCompile(`\bfor (fs-[0-9a-f]+)\b`)

// deleteLeakedFileSystems deletes EFS and S3 Files mount targets in the infrastructure VPC,
// because their network interfaces will block deletion of the subnets (and the infrastructure stack).
// These are left behind when a test creates a file system and doesn't clean it up.
// A file system is deleted along with its access points once it has no mount targets left;
// file systems that also have mount targets in other VPCs are kept.
func (m *InfrastructureManager) deleteLeakedFileSystems(infra *Infrastructure) error {
	if infra.vpc == "" {
		return nil
	}
	enis, err := m.getMountTargetNetworkInterfaces(infra.vpc)
	if err != nil {
		return err
	}
	if len(enis) == 0 {
		return nil
	}
	services, err := m.fileSystemServicesFor(enis)
	if err != nil {
		return err
	}
	for _, svc := range services {
		if err := deleteFileSystemsInVPC(context.TODO(), svc, infra.vpc, mountTargetDeletionPollInterval, mountTargetDeletionTimeout); err != nil {
			return err
		}
	}
	slog.Info("waiting for mount target ENIs to be deleted", "vpc", infra.vpc)
	err = wait.PollUntilContextTimeout(context.TODO(), mountTargetDeletionPollInterval, networkInterfaceDetachmentTimeout, true, func(ctx context.Context) (bool, error) {
		enis, err := m.getMountTargetNetworkInterfaces(infra.vpc)
		if err != nil {
			return false, err
		}
		return len(enis) == 0, nil
	})
	if err != nil {
		return fmt.Errorf("failed to wait for mount target ENIs to be deleted in VPC %s: %w", infra.vpc, err)
	}
	return nil
}

// getMountTargetNetworkInterfaces returns the ENIs in the specified VPC that belong to EFS or S3 Files mount targets
func (m *InfrastructureManager) getMountTargetNetworkInterfaces(vpcId string) ([]ec2types.NetworkInterface, error) {
	paginator := ec2.NewDescribeNetworkInterfacesPaginator(m.clients.EC2(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{vpcId},
			},
			{
				Name:   aws.String("interface-type"),
				Values: []string{mountTargetNetworkInterfaceType},
			},
		},
	})
	var enis []ec2types.NetworkInterface
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil, fmt.Errorf("failed to describe mount target ENIs: %w", err)
		}
		enis = append(enis, page.NetworkInterfaces...)
	}
	return enis, nil
}

// fileSystemServicesFor returns the services that own the given mount target ENIs.
// S3 Files is only called when one of its ENIs is present, so regions without S3 Files are unaffected.
// S3 Files can only list mount targets per file system, so its service is scoped to the
// file systems named in the ENI descriptions; their mount targets are then looked up through the API.
func (m *InfrastructureManager) fileSystemServicesFor(enis []ec2types.NetworkInterface) ([]fileSystemService, error) {
	var services []fileSystemService
	if slices.ContainsFunc(enis, func(eni ec2types.NetworkInterface) bool { return !isS3FilesNetworkInterface(eni) }) {
		services = append(services, &efsService{client: m.clients.EFS()})
	}
	var s3FilesFileSystemIDs []string
	for _, eni := range enis {
		if !isS3FilesNetworkInterface(eni) {
			continue
		}
		match := s3FilesFileSystemIDPattern.FindStringSubmatch(aws.ToString(eni.Description))
		if match == nil {
			return nil, fmt.Errorf("failed to find S3 Files file system ID in description of ENI %s: %q", aws.ToString(eni.NetworkInterfaceId), aws.ToString(eni.Description))
		}
		if !slices.Contains(s3FilesFileSystemIDs, match[1]) {
			s3FilesFileSystemIDs = append(s3FilesFileSystemIDs, match[1])
		}
	}
	if len(s3FilesFileSystemIDs) > 0 {
		services = append(services, &s3FilesService{client: m.clients.S3Files(), fileSystemIDs: s3FilesFileSystemIDs})
	}
	return services, nil
}

func isS3FilesNetworkInterface(eni ec2types.NetworkInterface) bool {
	return strings.HasPrefix(aws.ToString(eni.Description), s3FilesMountTargetDescriptionPrefix)
}

type mountTarget struct {
	id           string
	fileSystemID string
	vpcID        string
}

// fileSystemService is the set of operations needed to clean up file systems,
// implemented for both EFS and S3 Files.
type fileSystemService interface {
	name() string
	// mountTargetsInVPC returns all mount targets in the VPC, across all file systems
	mountTargetsInVPC(ctx context.Context, vpcID string) ([]mountTarget, error)
	// fileSystemMountTargets returns all mount targets of the file system, in any VPC
	fileSystemMountTargets(ctx context.Context, fileSystemID string) ([]mountTarget, error)
	deleteMountTarget(ctx context.Context, mountTargetID string) error
	deleteAccessPoints(ctx context.Context, fileSystemID string) error
	deleteFileSystem(ctx context.Context, fileSystemID string) error
}

// deleteFileSystemsInVPC deletes the mount targets in the VPC and waits for them to be gone.
// Each affected file system that has no remaining mount targets is then deleted, along with its access points.
func deleteFileSystemsInVPC(ctx context.Context, svc fileSystemService, vpcID string, pollInterval, timeout time.Duration) error {
	mountTargets, err := svc.mountTargetsInVPC(ctx, vpcID)
	if err != nil {
		return fmt.Errorf("failed to list %s mount targets in VPC %s: %w", svc.name(), vpcID, err)
	}
	var fileSystemIDs []string
	for _, mt := range mountTargets {
		if !slices.Contains(fileSystemIDs, mt.fileSystemID) {
			fileSystemIDs = append(fileSystemIDs, mt.fileSystemID)
		}
		slog.Info("deleting leaked mount target", "service", svc.name(), "mountTarget", mt.id, "fileSystem", mt.fileSystemID)
		if err := svc.deleteMountTarget(ctx, mt.id); err != nil {
			return fmt.Errorf("failed to delete %s mount target %s: %w", svc.name(), mt.id, err)
		}
		slog.Info("deleted leaked mount target", "service", svc.name(), "mountTarget", mt.id, "fileSystem", mt.fileSystemID)
	}
	for _, fileSystemID := range fileSystemIDs {
		var remaining []mountTarget
		err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(ctx context.Context) (bool, error) {
			mts, err := svc.fileSystemMountTargets(ctx, fileSystemID)
			if err != nil {
				return false, err
			}
			remaining = mts
			return !slices.ContainsFunc(mts, func(mt mountTarget) bool { return mt.vpcID == vpcID }), nil
		})
		if err != nil {
			return fmt.Errorf("failed to wait for %s mount targets of file system %s to be deleted: %w", svc.name(), fileSystemID, err)
		}
		if len(remaining) > 0 {
			slog.Info("not deleting file system with mount targets in other VPCs", "service", svc.name(), "fileSystem", fileSystemID, "mountTargets", len(remaining))
			continue
		}
		slog.Info("deleting leaked file system", "service", svc.name(), "fileSystem", fileSystemID)
		if err := svc.deleteAccessPoints(ctx, fileSystemID); err != nil {
			return fmt.Errorf("failed to delete access points of %s file system %s: %w", svc.name(), fileSystemID, err)
		}
		if err := svc.deleteFileSystem(ctx, fileSystemID); err != nil {
			return fmt.Errorf("failed to delete %s file system %s: %w", svc.name(), fileSystemID, err)
		}
		slog.Info("deleted leaked file system", "service", svc.name(), "fileSystem", fileSystemID)
	}
	if len(mountTargets) > 0 {
		slog.Info("deleted leaked mount targets", "service", svc.name(), "count", len(mountTargets), "fileSystems", fileSystemIDs)
	}
	return nil
}

type efsService struct {
	client *efs.Client
}

func (s *efsService) name() string {
	return "EFS"
}

func (s *efsService) mountTargetsInVPC(ctx context.Context, vpcID string) ([]mountTarget, error) {
	paginator := efs.NewDescribeFileSystemsPaginator(s.client, &efs.DescribeFileSystemsInput{})
	var mountTargets []mountTarget
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, fs := range page.FileSystems {
			if fs.NumberOfMountTargets == 0 {
				continue
			}
			mts, err := s.fileSystemMountTargets(ctx, aws.ToString(fs.FileSystemId))
			if err != nil {
				return nil, err
			}
			for _, mt := range mts {
				if mt.vpcID == vpcID {
					mountTargets = append(mountTargets, mt)
				}
			}
		}
	}
	return mountTargets, nil
}

func (s *efsService) fileSystemMountTargets(ctx context.Context, fileSystemID string) ([]mountTarget, error) {
	paginator := efs.NewDescribeMountTargetsPaginator(s.client, &efs.DescribeMountTargetsInput{
		FileSystemId: aws.String(fileSystemID),
	})
	var mountTargets []mountTarget
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			var notFound *efstypes.FileSystemNotFound
			if errors.As(err, &notFound) {
				return nil, nil
			}
			return nil, err
		}
		for _, mt := range page.MountTargets {
			mountTargets = append(mountTargets, mountTarget{
				id:           aws.ToString(mt.MountTargetId),
				fileSystemID: aws.ToString(mt.FileSystemId),
				vpcID:        aws.ToString(mt.VpcId),
			})
		}
	}
	return mountTargets, nil
}

func (s *efsService) deleteMountTarget(ctx context.Context, mountTargetID string) error {
	_, err := s.client.DeleteMountTarget(ctx, &efs.DeleteMountTargetInput{
		MountTargetId: aws.String(mountTargetID),
	})
	var notFound *efstypes.MountTargetNotFound
	if errors.As(err, &notFound) {
		return nil
	}
	return err
}

func (s *efsService) deleteAccessPoints(ctx context.Context, fileSystemID string) error {
	paginator := efs.NewDescribeAccessPointsPaginator(s.client, &efs.DescribeAccessPointsInput{
		FileSystemId: aws.String(fileSystemID),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			var notFound *efstypes.FileSystemNotFound
			if errors.As(err, &notFound) {
				return nil
			}
			return err
		}
		for _, ap := range page.AccessPoints {
			_, err := s.client.DeleteAccessPoint(ctx, &efs.DeleteAccessPointInput{
				AccessPointId: ap.AccessPointId,
			})
			var notFound *efstypes.AccessPointNotFound
			if err != nil && !errors.As(err, &notFound) {
				return err
			}
		}
	}
	return nil
}

func (s *efsService) deleteFileSystem(ctx context.Context, fileSystemID string) error {
	_, err := s.client.DeleteFileSystem(ctx, &efs.DeleteFileSystemInput{
		FileSystemId: aws.String(fileSystemID),
	})
	var notFound *efstypes.FileSystemNotFound
	if errors.As(err, &notFound) {
		return nil
	}
	return err
}

type s3FilesService struct {
	client *s3files.Client
	// fileSystemIDs are the file systems to look for mount targets in,
	// because ListMountTargets requires a file system or access point ID
	fileSystemIDs []string
}

func (s *s3FilesService) name() string {
	return "S3 Files"
}

func (s *s3FilesService) mountTargetsInVPC(ctx context.Context, vpcID string) ([]mountTarget, error) {
	var mountTargets []mountTarget
	for _, fileSystemID := range s.fileSystemIDs {
		mts, err := s.fileSystemMountTargets(ctx, fileSystemID)
		if err != nil {
			return nil, err
		}
		for _, mt := range mts {
			if mt.vpcID == vpcID {
				mountTargets = append(mountTargets, mt)
			}
		}
	}
	return mountTargets, nil
}

func (s *s3FilesService) fileSystemMountTargets(ctx context.Context, fileSystemID string) ([]mountTarget, error) {
	mts, err := s.listMountTargets(ctx, &s3files.ListMountTargetsInput{
		FileSystemId: aws.String(fileSystemID),
	})
	var notFound *s3filestypes.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return nil, nil
	}
	return mts, err
}

func (s *s3FilesService) listMountTargets(ctx context.Context, input *s3files.ListMountTargetsInput) ([]mountTarget, error) {
	paginator := s3files.NewListMountTargetsPaginator(s.client, input)
	var mountTargets []mountTarget
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, mt := range page.MountTargets {
			mountTargets = append(mountTargets, mountTarget{
				id:           aws.ToString(mt.MountTargetId),
				fileSystemID: aws.ToString(mt.FileSystemId),
				vpcID:        aws.ToString(mt.VpcId),
			})
		}
	}
	return mountTargets, nil
}

func (s *s3FilesService) deleteMountTarget(ctx context.Context, mountTargetID string) error {
	_, err := s.client.DeleteMountTarget(ctx, &s3files.DeleteMountTargetInput{
		MountTargetId: aws.String(mountTargetID),
	})
	var notFound *s3filestypes.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return nil
	}
	return err
}

func (s *s3FilesService) deleteAccessPoints(ctx context.Context, fileSystemID string) error {
	paginator := s3files.NewListAccessPointsPaginator(s.client, &s3files.ListAccessPointsInput{
		FileSystemId: aws.String(fileSystemID),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		var notFound *s3filestypes.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return nil
		} else if err != nil {
			return err
		}
		for _, ap := range page.AccessPoints {
			_, err := s.client.DeleteAccessPoint(ctx, &s3files.DeleteAccessPointInput{
				AccessPointId: ap.AccessPointId,
			})
			if err != nil && !errors.As(err, &notFound) {
				return err
			}
		}
	}
	return nil
}

func (s *s3FilesService) deleteFileSystem(ctx context.Context, fileSystemID string) error {
	// ForceDelete drops data not yet exported to the bucket. Without it, the
	// delete fails after the mount targets are gone, and the file system can
	// no longer be found from the VPC on the next pass.
	_, err := s.client.DeleteFileSystem(ctx, &s3files.DeleteFileSystemInput{
		FileSystemId: aws.String(fileSystemID),
		ForceDelete:  aws.Bool(true),
	})
	var notFound *s3filestypes.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return nil
	}
	return err
}
