package eksapi

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
)

// fakeS3Files models an S3 Files file system that keeps existing for a few
// GetFileSystem calls after DeleteFileSystem, like the real asynchronous delete.
type fakeS3Files struct {
	events        *[]string
	bucketARN     string
	deleted       bool
	getsUntilGone int
}

func (f *fakeS3Files) GetFileSystem(_ context.Context, in *s3files.GetFileSystemInput, _ ...func(*s3files.Options)) (*s3files.GetFileSystemOutput, error) {
	if f.deleted {
		if f.getsUntilGone <= 0 {
			*f.events = append(*f.events, "GetFileSystem:gone")
			return nil, &s3filestypes.ResourceNotFoundException{}
		}
		f.getsUntilGone--
	}
	*f.events = append(*f.events, "GetFileSystem:present")
	return &s3files.GetFileSystemOutput{FileSystemId: in.FileSystemId, Bucket: aws.String(f.bucketARN)}, nil
}

func (f *fakeS3Files) DeleteFileSystem(_ context.Context, _ *s3files.DeleteFileSystemInput, _ ...func(*s3files.Options)) (*s3files.DeleteFileSystemOutput, error) {
	*f.events = append(*f.events, "DeleteFileSystem")
	f.deleted = true
	return &s3files.DeleteFileSystemOutput{}, nil
}

func (f *fakeS3Files) ListFileSystems(_ context.Context, _ *s3files.ListFileSystemsInput, _ ...func(*s3files.Options)) (*s3files.ListFileSystemsOutput, error) {
	return &s3files.ListFileSystemsOutput{}, nil
}

type fakeS3 struct {
	events          *[]string
	deleteBucketErr error
}

func (f *fakeS3) ListObjectVersions(_ context.Context, _ *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	return &s3.ListObjectVersionsOutput{}, nil
}

func (f *fakeS3) DeleteObjects(_ context.Context, _ *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	return &s3.DeleteObjectsOutput{}, nil
}

func (f *fakeS3) DeleteBucket(_ context.Context, _ *s3.DeleteBucketInput, _ ...func(*s3.Options)) (*s3.DeleteBucketOutput, error) {
	*f.events = append(*f.events, "DeleteBucket")
	return &s3.DeleteBucketOutput{}, f.deleteBucketErr
}

func Test_deleteS3FilesFileSystemAndBucket_waitsForFileSystem(t *testing.T) {
	var events []string
	fs := &fakeS3Files{events: &events, bucketARN: "arn:aws:s3:::bucket", getsUntilGone: 2}
	err := deleteS3FilesFileSystemAndBucket(context.Background(), fs, &fakeS3{events: &events}, "fs-1", time.Millisecond, time.Second)
	assert.NoError(t, err)
	assert.Equal(t, []string{
		"GetFileSystem:present",
		"DeleteFileSystem",
		"GetFileSystem:present",
		"GetFileSystem:present",
		"GetFileSystem:gone",
		"DeleteBucket",
	}, events)
}

func Test_deleteS3FilesFileSystemAndBucket_fileSystemStillDeleting(t *testing.T) {
	var events []string
	fs := &fakeS3Files{events: &events, bucketARN: "arn:aws:s3:::bucket", getsUntilGone: 1 << 30}
	err := deleteS3FilesFileSystemAndBucket(context.Background(), fs, &fakeS3{events: &events}, "fs-1", time.Millisecond, 20*time.Millisecond)
	assert.NoError(t, err, "a file system that is still deleting must not block the stack deletion")
	assert.NotContains(t, events, "DeleteBucket")
}

func Test_deleteS3FilesFileSystemAndBucket_bucketStillAttached(t *testing.T) {
	var events []string
	fs := &fakeS3Files{events: &events, bucketARN: "arn:aws:s3:::bucket"}
	s3Fake := &fakeS3{events: &events, deleteBucketErr: &smithy.GenericAPIError{Code: "BucketHasS3FileSystemAttached"}}
	err := deleteS3FilesFileSystemAndBucket(context.Background(), fs, s3Fake, "fs-1", time.Millisecond, time.Second)
	assert.NoError(t, err, "a bucket that can't be deleted yet must not block the stack deletion")
	assert.Contains(t, events, "DeleteBucket")
}
