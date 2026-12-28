package storage

import (
	"errors"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func versionedClient(api *fakeS3API) *S3Client {
	return newS3ClientWithAPI(S3Config{Bucket: "media", Prefix: "cell-a"}, api, nil, logging.NewLogger())
}

func TestDeleteVersionsDeletesEveryVersionAndMarker(t *testing.T) {
	api := &fakeS3API{versions: func(in *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
		if aws.ToString(in.Prefix) != "cell-a/vod/t/" {
			t.Errorf("listed %q", aws.ToString(in.Prefix))
		}
		if in.KeyMarker == nil {
			return &s3.ListObjectVersionsOutput{
				Versions:    []types.ObjectVersion{{Key: aws.String("cell-a/vod/t/a"), VersionId: aws.String("v1")}},
				IsTruncated: aws.Bool(true), NextKeyMarker: aws.String("cell-a/vod/t/a"), NextVersionIdMarker: aws.String("v1"),
			}, nil
		}
		return &s3.ListObjectVersionsOutput{
			Versions:      []types.ObjectVersion{{Key: aws.String("cell-a/vod/t/b"), VersionId: aws.String("v2")}},
			DeleteMarkers: []types.DeleteMarkerEntry{{Key: aws.String("cell-a/vod/t/b"), VersionId: aws.String("v3")}},
		}, nil
	}}
	n, err := versionedClient(api).DeleteVersions(t.Context(), "vod/t/")
	if err != nil || n != 3 {
		t.Fatalf("deleted %d, %v, want 3", n, err)
	}
	var deleted []string
	for _, call := range api.delObjsIn {
		for _, object := range call.Delete.Objects {
			deleted = append(deleted, aws.ToString(object.Key)+"@"+aws.ToString(object.VersionId))
		}
	}
	if want := []string{"cell-a/vod/t/a@v1", "cell-a/vod/t/b@v2", "cell-a/vod/t/b@v3"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %v, want %v", deleted, want)
	}
}

func TestDeleteVersionsTellsAnUnknownStoreFromAFailure(t *testing.T) {
	object := []*s3.ListObjectsV2Output{{Contents: []types.Object{{Key: aws.String("cell-a/clips/x")}}}}
	answer := func(err error) func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
		return func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			return &s3.ListObjectVersionsOutput{}, err
		}
	}
	for name, tc := range map[string]struct {
		api     *fakeS3API
		unknown bool
		fails   bool
	}{
		"not implemented":          {&fakeS3API{versions: answer(&smithy.GenericAPIError{Code: "NotImplemented"})}, true, true},
		"no permission to list":    {&fakeS3API{versions: answer(&smithy.GenericAPIError{Code: "AccessDenied"})}, true, true},
		"answers without versions": {&fakeS3API{versions: answer(nil), listPages: object}, true, true},
		"server error":             {&fakeS3API{versions: answer(&smithy.GenericAPIError{Code: "SlowDown"})}, false, true},
		"empty bucket":             {&fakeS3API{versions: answer(nil)}, false, false},
		"another object has version": {&fakeS3API{listPages: object, versions: func(in *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			if aws.ToString(in.Prefix) != "cell-a/clips/x" {
				return &s3.ListObjectVersionsOutput{}, nil
			}
			return &s3.ListObjectVersionsOutput{Versions: []types.ObjectVersion{{Key: in.Prefix, VersionId: aws.String("null")}}}, nil
		}}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := versionedClient(tc.api).DeleteVersions(t.Context(), "vod/t/")
			if errors.Is(err, ErrVersionsNotListed) != tc.unknown || (err != nil) != tc.fails {
				t.Fatalf("err = %v, want unknown %v and an error %v", err, tc.unknown, tc.fails)
			}
			if len(tc.api.delObjsIn) != 0 {
				t.Error("an object outside the prefix was deleted")
			}
		})
	}
}

func TestDeleteVersionsReportsAVersionTheStoreKept(t *testing.T) {
	api := &fakeS3API{
		versions: func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			return &s3.ListObjectVersionsOutput{Versions: []types.ObjectVersion{{Key: aws.String("cell-a/vod/t/a"), VersionId: aws.String("v1")}}}, nil
		},
		delObjsOut: func(*s3.DeleteObjectsInput) *s3.DeleteObjectsOutput {
			return &s3.DeleteObjectsOutput{Errors: []types.Error{{Key: aws.String("cell-a/vod/t/a"), Code: aws.String("AccessDenied")}}}
		},
	}
	if _, err := versionedClient(api).DeleteVersions(t.Context(), "vod/t/"); err == nil || errors.Is(err, ErrVersionsNotListed) {
		t.Fatalf("err = %v, want the store's refusal", err)
	}
}

func TestVisitVersionsNamesDeletedObjectsOfEveryPage(t *testing.T) {
	api := &fakeS3API{versions: func(in *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
		if in.KeyMarker == nil {
			return &s3.ListObjectVersionsOutput{
				Versions:    []types.ObjectVersion{{Key: aws.String("cell-a/vod/t/a"), VersionId: aws.String("v1")}},
				IsTruncated: aws.Bool(true), NextKeyMarker: aws.String("cell-a/vod/t/a"), NextVersionIdMarker: aws.String("v1"),
			}, nil
		}
		return &s3.ListObjectVersionsOutput{DeleteMarkers: []types.DeleteMarkerEntry{{Key: aws.String("cell-a/vod/t/b"), VersionId: aws.String("v3")}}}, nil
	}}
	var keys []string
	if err := versionedClient(api).VisitVersions(t.Context(), "vod/t/", func(key string) { keys = append(keys, key) }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"vod/t/a", "vod/t/b"}; !slices.Equal(keys, want) {
		t.Errorf("keys = %v, want %v", keys, want)
	}
}

func TestKeepsVersions(t *testing.T) {
	for name, tc := range map[string]struct {
		api            *fakeS3API
		keeps, unknown bool
	}{
		"never versioned": {api: &fakeS3API{}},
		"enabled":         {api: &fakeS3API{versioning: types.BucketVersioningStatusEnabled}, keeps: true},
		"suspended":       {api: &fakeS3API{versioning: types.BucketVersioningStatusSuspended}, keeps: true},
		"not told":        {api: &fakeS3API{versioningErr: &smithy.GenericAPIError{Code: "AccessDenied"}}, unknown: true},
	} {
		if keeps, err := versionedClient(tc.api).KeepsVersions(t.Context()); keeps != tc.keeps || errors.Is(err, ErrVersionsNotListed) != tc.unknown {
			t.Errorf("%s: %v, %v", name, keeps, err)
		}
	}
}
