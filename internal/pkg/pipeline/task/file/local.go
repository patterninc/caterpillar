package file

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"fmt"
	"github.com/bmatcuk/doublestar"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/record"
)

const (
	fileScheme       = `file`
	filePrefix       = fileScheme + `://`
	filePrefixLength = len(filePrefix)
)

type localReader struct {
	newestByStem bool
}

func newLocalReader(f *file) (reader, error) {
	return &localReader{newestByStem: f.NewestByStem}, nil
}

func (r *localReader) read(path string) (io.ReadCloser, error) {

	inputFile, err := os.Open(path[getPathIndex(path):])
	if err != nil {
		return nil, err
	}

	return inputFile, nil

}

func (r *localReader) parse(glob string) ([]source, error) {

	matches, err := doublestar.Glob(glob)
	if err != nil {
		return nil, err
	}

	if len(matches) == 0 {
		return nil, fmt.Errorf("no files found at %s", glob)
	}

	paths := make([]source, 0, len(matches))
	for _, path := range matches {
		s := source{path: path}
		if r.newestByStem {
			info, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			s.modified = info.ModTime()
		}
		paths = append(paths, s)
	}

	return paths, nil

}

func writeLocalFile(f *file, rec *record.Record, reader io.Reader) error {

	path, err := f.Path.Get(rec)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	err = os.MkdirAll(dir, os.ModePerm)
	if err != nil {
		return err
	}

	outputFile, err := os.Create((path[getPathIndex(path):]))
	if err != nil {
		return err
	}
	defer outputFile.Close()

	_, err = io.Copy(outputFile, reader)
	if err != nil {
		return err
	}

	return nil

}

func getPathIndex(path string) int {

	// let's figure out if we need to trim filePrefix
	index := strings.Index(path, filePrefix)
	if index == 0 {
		index += filePrefixLength
	} else {
		index = 0
	}

	return index

}
