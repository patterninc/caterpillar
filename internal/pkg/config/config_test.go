package config

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const testConfig = `name: '{{ env "CONFIG_TEST_NAME" }}'
id: '{{ macro "uuid" }}'
item: '{{ context "item" }}'
`

type testPipeline struct {
	Name string `yaml:"name"`
	ID   String `yaml:"id"`
	Item String `yaml:"item"`
}

type fakeS3Client struct {
	getObject func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

func (f fakeS3Client) GetObject(ctx context.Context, input *s3.GetObjectInput, options ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return f.getObject(ctx, input, options...)
}

func TestLoadLocalConfig(t *testing.T) {
	t.Setenv("CONFIG_TEST_NAME", "local")
	path := filepath.Join(t.TempDir(), "pipeline.yaml")
	if err := os.WriteFile(path, []byte(testConfig), 0600); err != nil {
		t.Fatal(err)
	}
	useS3Client(t, func(context.Context, string) (s3ObjectGetter, error) {
		t.Fatal("local config must not create an S3 client")
		return nil, nil
	})

	var pipeline testPipeline
	if err := Load(path, &pipeline); err != nil {
		t.Fatal(err)
	}
	assertConfig(t, pipeline, "local")
}

func TestLoadS3Config(t *testing.T) {
	for _, region := range []string{"", "eu-west-1"} {
		t.Run("region="+region, func(t *testing.T) {
			t.Setenv("AWS_REGION", region)
			t.Setenv("CONFIG_TEST_NAME", "remote")
			body := &trackedBody{Reader: strings.NewReader(testConfig)}
			calls := 0
			useS3Client(t, func(_ context.Context, gotRegion string) (s3ObjectGetter, error) {
				wantRegion := region
				if wantRegion == "" {
					wantRegion = "us-west-2"
				}
				if gotRegion != wantRegion {
					t.Fatalf("region = %q, want %q", gotRegion, wantRegion)
				}
				return fakeS3Client{getObject: func(_ context.Context, input *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
					calls++
					if *input.Bucket != "my-bucket" || *input.Key != "path/pipeline.yaml" {
						t.Fatalf("unexpected S3 input: %+v", input)
					}
					return &s3.GetObjectOutput{Body: body}, nil
				}}, nil
			})

			var pipeline testPipeline
			if err := Load("s3://my-bucket/path/pipeline.yaml", &pipeline); err != nil {
				t.Fatal(err)
			}
			assertConfig(t, pipeline, "remote")
			if calls != 1 || !body.closed {
				t.Fatalf("GetObject calls = %d, body closed = %v", calls, body.closed)
			}
		})
	}
}

func TestLoadBadS3URI(t *testing.T) {
	useS3Client(t, func(context.Context, string) (s3ObjectGetter, error) {
		t.Fatal("invalid URI must not create an S3 client")
		return nil, nil
	})
	for _, uri := range []string{"s3://", "s3://my-bucket", "s3:///pipeline.yaml", "s3://my-bucket/"} {
		t.Run(uri, func(t *testing.T) {
			var pipeline testPipeline
			err := Load(uri, &pipeline)
			if err == nil || !strings.Contains(err.Error(), uri) {
				t.Fatalf("expected an error naming %q, got %v", uri, err)
			}
		})
	}
}

func TestLoadS3ReadErrors(t *testing.T) {
	readError := errors.New("read failed")
	for _, failure := range []string{"client", "get", "body"} {
		t.Run(failure, func(t *testing.T) {
			body := &trackedBody{Reader: errorReader{err: readError}}
			useS3Client(t, func(context.Context, string) (s3ObjectGetter, error) {
				if failure == "client" {
					return nil, readError
				}
				return fakeS3Client{getObject: func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
					if failure == "get" {
						return nil, readError
					}
					return &s3.GetObjectOutput{Body: body}, nil
				}}, nil
			})
			uri := "s3://my-bucket/path/pipeline.yaml"
			var pipeline testPipeline
			err := Load(uri, &pipeline)
			if !errors.Is(err, readError) || !strings.Contains(err.Error(), uri) {
				t.Fatalf("expected wrapped read error naming URI, got %v", err)
			}
			if failure == "body" && !body.closed {
				t.Fatal("body not closed after read error")
			}
		})
	}
}

func useS3Client(t *testing.T, factory func(context.Context, string) (s3ObjectGetter, error)) {
	t.Helper()
	original := newS3Client
	newS3Client = factory
	t.Cleanup(func() { newS3Client = original })
}

func assertConfig(t *testing.T, pipeline testPipeline, name string) {
	t.Helper()
	id, _ := setMacroPlaceholder("uuid")
	item, _ := setContextPlaceholder("item")
	if pipeline.Name != name || pipeline.ID != String(id) || pipeline.Item != String(item) {
		t.Fatalf("unexpected rendered config: %+v", pipeline)
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true
	return nil
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }
