package converter

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/patterninc/caterpillar/internal/pkg/pipeline/ack"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/record"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/task"
)

type converterOutput struct {
	Data     []byte
	Metadata map[string]string
}

type converter interface {
	convert(data []byte, delimiter string) ([]converterOutput, error)
}

type core struct {
	task.Base `yaml:",inline" json:",inline"`
	convert   func([]byte, string) ([]converterOutput, error) `yaml:"-" json:"-"`
	Delimiter string                                          `yaml:"delimiter,omitempty" json:"delimiter,omitempty" default:"\t"`

	extensions map[string]*core
}

type mapper struct {
	Name      string `yaml:"name" json:"name"`
	Format    string `yaml:"format" json:"format"`
	Delimiter string `yaml:"delimiter,omitempty" json:"delimiter,omitempty" default:"\t"`

	Extensions map[string]*core `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

func New() (task.Task, error) {
	return &core{}, nil
}

func (c *core) UnmarshalYAML(unmarshal func(interface{}) error) error {

	// supported formats
	formats := map[string]converter{
		`csv`:      new(csv),
		`html`:     new(html),
		`sst`:      new(sst),
		`tsv`:      new(tsv),
		`xlsx`:     new(xlsx),
		`xls`:      new(xls),
		`eml`:      new(eml),
		`protobuf`: new(protobuf),
	}

	// let's figure out what converter we'll use
	m := &mapper{}
	if err := unmarshal(&m); err != nil {
		return err
	}

	if m.Format == `by_extension` {
		if len(m.Extensions) == 0 {
			return fmt.Errorf("format by_extension requires at least one entry under extensions")
		}
		c.extensions = make(map[string]*core, len(m.Extensions))
		for ext, cv := range m.Extensions {
			if cv == nil || cv.convert == nil {
				return fmt.Errorf("extension %q: format must be one of the supported converters", ext)
			}
			c.extensions[strings.ToLower(strings.TrimPrefix(ext, `.`))] = cv
		}
		c.Base.Name = m.Name
		return nil
	}

	obj, found := formats[m.Format]
	if !found {
		return fmt.Errorf(task.ErrUnsupportedFieldValue, `format`, m.Format)
	}

	// let's set context for converter
	if err := unmarshal(obj); err != nil {
		return err
	}

	c.convert = obj.convert
	c.Delimiter = m.Delimiter
	c.Base.Name = m.Name

	return nil

}

func (c *core) Run(input <-chan *record.Record, output chan<- *record.Record) error {

	for {
		r, ok := c.GetRecord(input)
		if !ok {
			break
		}

		cv := c
		if c.extensions != nil {
			fileName, _ := r.GetContextValue(string(task.CtxKeyFileNameWrite))
			cv = c.extensions[strings.TrimPrefix(filepath.Ext(fileName), `.`)]
			if cv == nil {
				return ack.Rejected(r.Context, fmt.Errorf("no converter configured for file %q", fileName))
			}
		}

		outputs, err := cv.convert(r.Data, cv.Delimiter)
		if err != nil {
			return ack.Rejected(r.Context, err)
		}

		for _, out := range outputs {
			if out.Data != nil {
				// Add metadata to context
				for k, v := range out.Metadata {
					r.SetContextValue(k, v)
				}

				c.SendData(r.Context, out.Data, output)
			}
		}

		ack.Release(r.Context)
	}

	return nil

}
