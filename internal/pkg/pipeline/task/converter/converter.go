package converter

import (
	"fmt"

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
}

// mapper reads only the shared fields the converter honours. task_concurrency
// and context are left unread: the csv converter keeps per-task state that
// concurrent workers would race on.
type mapper struct {
	Name        string `yaml:"name" json:"name"`
	Format      string `yaml:"format" json:"format"`
	Delimiter   string `yaml:"delimiter,omitempty" json:"delimiter,omitempty" default:"\t"`
	FailOnError bool   `yaml:"fail_on_error,omitempty" json:"fail_on_error,omitempty"`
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
	c.Base.FailOnError = m.FailOnError

	return nil

}

func (c *core) Run(input <-chan *record.Record, output chan<- *record.Record) error {

	for {
		r, ok := c.GetRecord(input)
		if !ok {
			break
		}

		outputs, err := c.convert(r.Data, c.Delimiter)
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
