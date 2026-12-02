package converter

import (
	"bytes"
	csvEncoder "encoding/csv"
	"strings"
)

// tsv has no quoting: quotes are kept as data, and a tab or newline inside a
// field is not supported.
type tsv struct{}

func (t *tsv) convert(data []byte, _ string) ([]converterOutput, error) {

	var buff bytes.Buffer
	writer := csvEncoder.NewWriter(&buff)

	for line := range strings.SplitSeq(string(bytes.TrimPrefix(data, utf8BOM)), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		if err := writer.Write(strings.Split(line, "\t")); err != nil {
			return nil, err
		}
	}
	writer.Flush()

	return []converterOutput{{Data: buff.Bytes()}}, nil

}
