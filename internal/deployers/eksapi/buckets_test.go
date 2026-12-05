package eksapi

import (
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/stretchr/testify/assert"
)

func Test_bucketNameFromARN(t *testing.T) {
	name, err := bucketNameFromARN("arn:aws:s3:::e2e-bucket-123")
	assert.NoError(t, err)
	assert.Equal(t, "e2e-bucket-123", name)

	_, err = bucketNameFromARN("arn:aws:s3:::")
	assert.Error(t, err)
	_, err = bucketNameFromARN("arn:aws:s3:us-west-2:123456789012:accesspoint/ap")
	assert.Error(t, err)
	_, err = bucketNameFromARN("e2e-bucket-123")
	assert.Error(t, err)
}

func Test_orphanedBuckets(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	old := aws.Time(now.Add(-7 * time.Hour))
	young := aws.Time(now.Add(-time.Hour))
	bucket := func(name string, created *time.Time) s3types.Bucket {
		return s3types.Bucket{Name: aws.String(name), BucketArn: aws.String("arn:aws:s3:::" + name), CreationDate: created}
	}
	buckets := []s3types.Bucket{
		// stack is gone; the name is truncated in the middle of the run ID
		bucket("nitro-sandbox-e2e-s3f-123-kubetest2-eksapi-001c9e1a-f2", old),
		// stack still exists, so the stack sweep handles it
		bucket("nitro-sandbox-e2e-s3f-123-kubetest2-eksapi-17471fd9-ae", old),
		// stack is gone, but the bucket is too young
		bucket("nitro-sandbox-e2e-s3f-123-kubetest2-eksapi-18846c41-8c", young),
		// not named after a kubetest2 stack
		bucket("unrelated-bucket", old),
		// named after a gone kubetest2 stack, but not an S3 Files test bucket
		bucket("other-team-kubetest2-eksapi-2a0a4fa6-79", old),
	}
	liveStacks := []string{"kubetest2-eksapi-17471fd9-ae6f-4d0e-9d3a-6f2f7c1c2b10"}
	assert.Equal(t, []string{"arn:aws:s3:::nitro-sandbox-e2e-s3f-123-kubetest2-eksapi-001c9e1a-f2"},
		orphanedBucketARNs(buckets, liveStacks, now, 6*time.Hour))
}

func Test_otherFileSystemsUsingBucket(t *testing.T) {
	fileSystems := []s3filestypes.ListFileSystemsDescription{
		{FileSystemId: aws.String("fs-deleted")},
		{FileSystemId: aws.String("fs-other")},
	}
	assert.Equal(t, []string{"fs-other"}, otherFileSystemsUsingBucket(fileSystems, "fs-deleted"))
	assert.Empty(t, otherFileSystemsUsingBucket(fileSystems[:1], "fs-deleted"))
}

func Test_objectVersionBatches(t *testing.T) {
	var versions []s3types.ObjectVersion
	for i := range 1500 {
		versions = append(versions, s3types.ObjectVersion{Key: aws.String(fmt.Sprintf("k%d", i)), VersionId: aws.String(fmt.Sprintf("v%d", i))})
	}
	markers := []s3types.DeleteMarkerEntry{{Key: aws.String("gone"), VersionId: aws.String("m1")}}
	batches := objectVersionBatches(versions, markers)
	if assert.Len(t, batches, 2) {
		assert.Len(t, batches[0], 1000)
		assert.Len(t, batches[1], 501)
		assert.Equal(t, s3types.ObjectIdentifier{Key: aws.String("k0"), VersionId: aws.String("v0")}, batches[0][0])
		assert.Equal(t, s3types.ObjectIdentifier{Key: aws.String("gone"), VersionId: aws.String("m1")}, batches[1][500])
	}
	assert.Empty(t, objectVersionBatches(nil, nil))
}
