package config

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"text/template"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/itchyny/gojq"
	"gopkg.in/yaml.v3"

	"github.com/patterninc/caterpillar/internal/pkg/jq"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/record"
	s3client "github.com/patterninc/caterpillar/internal/pkg/pipeline/task/file/s3_client"
)

const (
	templateName     = `render`
	placeholderRegex = "([a-zA-Z0-9_-]+?)"
)

type s3ObjectGetter interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

var newS3Client = func(ctx context.Context, region string) (s3ObjectGetter, error) {
	return s3client.New(ctx, region)
}

// Generic String type that can evaluate both macro and context templates
type String string

// Evaluate macros and context templates
func (s String) Get(r *record.Record) (string, error) {
	// Only evaluate macros
	resolveMacro := evaluateMacro(string(s))
	if r == nil {
		return resolveMacro, nil
	}

	return evaluateContext(resolveMacro, r)

}

func (s String) GetJQ(r *record.Record) (*jq.Query, error) {

	evaluatedString, err := s.Get(r)
	if err != nil {
		return nil, err
	}

	query, err := gojq.Parse(evaluatedString)
	if err != nil {
		return nil, err
	}

	jqQuery := jq.Query(*query)

	return &jqQuery, nil

}

func Load(configFile string, obj interface{}) error {

	content, err := readConfigFile(configFile)
	if err != nil {
		return err
	}

	// inject secrets
	configTemplate := template.New(templateName).Funcs(template.FuncMap{
		"env":     getEnvironmentVariable, // returns environment variable
		"macro":   setMacroPlaceholder,    // set placeholder string for macro replacement
		"secret":  getSecret,              // we use this template function to inject secrets from parameter store
		"context": setContextPlaceholder,  // set placeholder string for context replacement
		// indent: add `n` spaces after every newline in the value (useful when
		// injecting multiline values into YAML block scalars)
		"indent": func(n int, v string) string {
			pad := strings.Repeat(" ", n)
			v = strings.ReplaceAll(v, "\r\n", "\n")
			return strings.ReplaceAll(v, "\n", "\n"+pad)
		},
	})

	parsedTemplate, err := configTemplate.Parse(string(content))
	if err != nil {
		return err
	}

	var preparedContext strings.Builder
	if err := parsedTemplate.Execute(&preparedContext, nil); err != nil {
		return err
	}

	// unmarshal object
	if err := yaml.Unmarshal([]byte(preparedContext.String()), obj); err != nil {
		return err
	}

	return nil

}

func readConfigFile(configFile string) ([]byte, error) {
	if !strings.HasPrefix(configFile, "s3://") {
		return os.ReadFile(configFile)
	}

	content, err := readS3Config(configFile)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", configFile, err)
	}
	return content, nil
}

func readS3Config(uri string) ([]byte, error) {
	bucket, key, err := s3client.ParseURI(uri)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, fmt.Errorf("invalid S3 URI: %s", uri)
	}

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}
	ctx := context.Background()
	client, err := newS3Client(ctx, region)
	if err != nil {
		return nil, err
	}
	object, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	defer object.Body.Close()
	return io.ReadAll(object.Body)
}
