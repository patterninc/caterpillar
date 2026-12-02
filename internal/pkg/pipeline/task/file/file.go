package file

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/patterninc/caterpillar/internal/pkg/config"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/ack"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/record"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/task"
	"github.com/patterninc/caterpillar/internal/pkg/textutil"
	"golang.org/x/sync/errgroup"
)

const (
	defaultPath            = `/tmp/caterpillar.txt`
	defaultRegion          = `us-west-2`
	defaultDelimiter       = "\n"
	defaultSuccessFileName = `_SUCCESS`
)

type reader interface {
	read(string) (io.ReadCloser, error)
	parse(string) ([]source, error)
}

type source struct {
	path     string
	modified time.Time
}

var (
	ctx     = context.Background()
	readers = map[string]func(*file) (reader, error){
		s3Scheme:   newS3Reader,
		fileScheme: newLocalReader,
	}
	writers = map[string]func(*file, *record.Record, io.Reader) error{
		s3Scheme:   writeS3File,
		fileScheme: writeLocalFile,
	}
)

type file struct {
	task.Base       `yaml:",inline" json:",inline"`
	Path            config.String            `yaml:"path,omitempty" json:"path,omitempty"`
	SuccessFile     bool                     `yaml:"success_file,omitempty" json:"success_file,omitempty"`
	SuccessFileName config.String            `yaml:"success_file_name,omitempty" json:"success_file_name,omitempty"`
	Region          string                   `yaml:"region,omitempty" json:"region,omitempty"`
	StorageClass    storageClass             `yaml:"storage_class,omitempty" json:"storage_class,omitempty"`
	Tags            map[string]config.String `yaml:"tags,omitempty" json:"tags,omitempty"`
	Delimiter       string                   `yaml:"delimiter,omitempty" json:"delimiter,omitempty"`
	NewestByStem    bool                     `yaml:"newest_by_stem,omitempty" json:"newest_by_stem,omitempty"`
}

func New() (task.Task, error) {
	ensureStorageClasses()
	return &file{
		Path:            defaultPath,
		Region:          defaultRegion,
		StorageClass:    defaultStorageClass,
		Delimiter:       defaultDelimiter,
		SuccessFileName: defaultSuccessFileName,
	}, nil
}

func (f *file) Run(input <-chan *record.Record, output chan<- *record.Record) error {

	if err := validateStorageClass(f.StorageClass); err != nil {
		return err
	}

	// let's check if we read file or we write file...
	if input != nil && output != nil {
		return task.ErrPresentInputOutput
	}

	// do we send data to output?
	if input == nil {
		if err := f.readFile(output); err != nil {
			return err
		}
	} else {
		if err := f.writeFile(input); err != nil {
			return err
		}

		// do we need to write _SUCCESS file?
		if f.SuccessFile {
			if err := f.writeSuccessFile(); err != nil {
				return err
			}
		}
	}

	return nil

}

func (f *file) readFile(output chan<- *record.Record) error {

	// let's get the glob
	glob, err := f.Path.Get(nil)
	if err != nil {
		return err
	}

	// Determine the scheme from the path
	parsedURL, err := url.Parse(glob)
	if err != nil {
		return err
	}
	pathScheme := parsedURL.Scheme
	if pathScheme == `` {
		pathScheme = fileScheme
	}

	newReaderFunction, found := readers[pathScheme]
	if !found {
		return unknownSchemeError(pathScheme)
	}

	// let's create a reader
	reader, err := newReaderFunction(f)
	if err != nil {
		return err
	}

	// let's parse the glob to get all paths
	paths, err := reader.parse(glob)
	if err != nil {
		return err
	}

	if f.NewestByStem {
		paths = newestByStem(paths)
	}

	// if no paths are found, return nil
	if len(paths) == 0 {
		return nil
	}

	// set the error group limit to the minimum of the task concurrency and the number of paths
	g, gctx := errgroup.WithContext(context.Background())
	g.SetLimit(min(f.GetTaskConcurrency(), len(paths)))

	// iterate over the paths and emit the file
	for _, path := range paths {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			return f.emitFile(reader, path.path, output)
		})
	}

	return g.Wait()

}

// newestByStem keeps the most recently modified of the files that share a
// directory and a name without its extension.
func newestByStem(paths []source) []source {

	kept := make([]source, 0, len(paths))
	index := make(map[string]int, len(paths))

	for _, p := range paths {
		stem, base := p.path, filepath.Base(p.path)
		if ext := filepath.Ext(base); ext != base {
			stem = strings.TrimSuffix(p.path, ext)
		}
		i, found := index[stem]
		switch {
		case !found:
			index[stem] = len(kept)
			kept = append(kept, p)
		case p.modified.After(kept[i].modified):
			log.Printf("newest_by_stem: reading %s, skipping %s", p.path, kept[i].path)
			kept[i] = p
		default:
			log.Printf("newest_by_stem: reading %s, skipping %s", kept[i].path, p.path)
		}
	}

	return kept

}

func (f *file) emitFile(r reader, path string, output chan<- *record.Record) error {

	readerCloser, err := r.read(path)
	if err != nil {
		return err
	}
	defer readerCloser.Close()

	content, err := io.ReadAll(readerCloser)
	if err != nil {
		return err
	}

	fileName := textutil.SlugifyFileName(filepath.Base(path))
	rc := &record.Record{Context: ctx}
	rc.SetContextValue(string(task.CtxKeyFileNameWrite), fileName)
	rc.SetContextValue(string(task.CtxKeyFilePathWrite), textutil.SlugifyFilePath(path))

	f.SendData(rc.Context, content, output)

	return nil

}

// abort settles rc as failed, then returns err, so a source deferring
// acknowledgement redelivers the record rather than waiting forever for a
// write that will never happen.
//
// Only rc is rejected, never the records queued behind it: sibling workers are
// still running and will write those, and the pipeline rejects whatever is
// genuinely left over once every worker has returned.
func (f *file) abort(rc *record.Record, err error) error {

	ack.Reject(rc.Context)

	return err

}

func (f *file) writeFile(input <-chan *record.Record) error {

	for {
		rc, ok := f.GetRecord(input)
		if !ok {
			break
		}

		// Evaluate the path with the record context
		path, err := f.Path.Get(rc)
		if err != nil {
			return f.abort(rc, err)
		}

		// Determine the scheme from the evaluated path
		parsedURL, err := url.Parse(path)
		if err != nil {
			return f.abort(rc, err)
		}
		pathScheme := parsedURL.Scheme
		if pathScheme == `` {
			pathScheme = fileScheme
		}

		var fs file

		fs = *f
		filePath, found := rc.GetContextValue(string(task.CtxKeyArchiveFileNameWrite))
		if found {
			if filePath == "" {
				log.Fatal("required file path")
			}

			filePath = strings.ReplaceAll(filePath, "\\", "/")

			fs.Path = f.Path + config.String(filePath)
		}

		writerFunction, found := writers[pathScheme]
		if !found {
			return f.abort(rc, unknownSchemeError(pathScheme))
		}
		if err := writerFunction(&fs, rc, bytes.NewReader(rc.Data)); err != nil {
			return f.abort(rc, err)
		}

		ack.Release(rc.Context)
	}

	return nil

}

func (f *file) writeSuccessFile() error {

	successFileName, err := f.SuccessFileName.Get(nil)
	if err != nil {
		return err
	}

	path, err := f.Path.Get(nil)
	if err != nil {
		return err
	}

	if i := strings.LastIndex(path, "/"); i >= 0 {
		successFileName = path[0:i+1] + successFileName
	}

	// Determine the scheme from the path
	parsedURL, err := url.Parse(path)
	if err != nil {
		return err
	}
	pathScheme := parsedURL.Scheme
	if pathScheme == `` {
		pathScheme = fileScheme
	}

	writerFunction, found := writers[pathScheme]
	if !found {
		return unknownSchemeError(pathScheme)
	}

	successFile := &file{
		Path:         config.String(successFileName),
		Region:       f.Region,
		StorageClass: f.StorageClass,
		Tags:         f.Tags,
	}

	return writerFunction(successFile, nil, bytes.NewReader([]byte{}))

}

func unknownSchemeError(scheme string) error {
	return fmt.Errorf("unknown scheme: %s", scheme)
}
