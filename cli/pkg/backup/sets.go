package backup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// SetPrefix starts the name of the directory that holds one backup; the time
	// at which the backup started follows it.
	SetPrefix     = "frameworks-backup-"
	setTimeLayout = "20060102T150405Z"
	// setDepth is how many directories below a location are searched for backups.
	setDepth = 4
)

// SetName is the name of the directory of a backup that started at a time.
func SetName(started time.Time) string { return SetPrefix + started.UTC().Format(setTimeLayout) }

// Set is one backup found below a location.
type Set struct {
	Location string
	Cluster  string
	Started  time.Time
	// Complete is false for a backup that has no manifest. Its files can still
	// hold data.
	Complete bool
}

// FindSets lists the backups at a location and in the directories below it,
// oldest first. A location that holds none returns an empty list; one that does
// not exist or cannot be read is an error.
func FindSets(ctx context.Context, loc Location) ([]Set, error) {
	sets, err := findSets(ctx, loc, setDepth)
	slices.SortFunc(sets, func(a, b Set) int {
		if c := a.Started.Compare(b.Started); c != 0 {
			return c
		}
		return cmp.Compare(a.Location, b.Location)
	})
	return sets, err
}

func findSets(ctx context.Context, loc Location, depth int) ([]Set, error) {
	named, isNamed := setTime(path.Base(loc.String()))
	reader, err := loc.Open(ctx, ManifestName)
	switch {
	case err == nil:
		_ = reader.Close()
		m, readErr := ReadManifest(ctx, loc)
		if readErr != nil {
			return nil, readErr
		}
		return []Set{{Location: loc.String(), Cluster: m.Cluster, Started: m.CreatedAt, Complete: true}}, nil
	case !errors.Is(err, ErrNotFound):
		return nil, err
	case isNamed:
		return []Set{{Location: loc.String(), Started: named}}, nil
	}
	names, err := loc.Children(ctx)
	if err != nil {
		return nil, err
	}
	if len(names) > 0 && depth == 0 {
		return nil, fmt.Errorf("%s has more directories below it than are searched for backups; name a deeper location", loc)
	}
	var sets []Set
	for _, name := range names {
		below, belowErr := findSets(ctx, loc.Child(name), depth-1)
		if belowErr != nil {
			return nil, belowErr
		}
		sets = append(sets, below...)
	}
	return sets, nil
}

func setTime(name string) (time.Time, bool) {
	stamp, found := strings.CutPrefix(name, SetPrefix)
	if !found {
		return time.Time{}, false
	}
	started, err := time.Parse(setTimeLayout, stamp)
	return started, err == nil
}

// Children returns the names of the directories in the directory.
func (d LocalDir) Children(context.Context) ([]string, error) {
	entries, err := os.ReadDir(string(d))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		// A link can lead to the backups too.
		if entry.IsDir() {
			names = append(names, entry.Name())
		} else if entry.Type()&os.ModeSymlink != 0 {
			target, statErr := os.Stat(filepath.Join(string(d), entry.Name()))
			if statErr != nil {
				return nil, statErr
			}
			if target.IsDir() {
				names = append(names, entry.Name())
			}
		}
	}
	return names, nil
}

// Children returns the names of the prefixes directly under the prefix.
func (p S3Prefix) Children(ctx context.Context) ([]string, error) {
	prefix := p.Prefix
	if prefix != "" {
		prefix += "/"
	}
	var names []string
	for input := (&s3.ListObjectsV2Input{Bucket: aws.String(p.Bucket), Prefix: aws.String(prefix), Delimiter: aws.String("/")}); ; {
		page, err := p.client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", p, err)
		}
		for _, common := range page.CommonPrefixes {
			if name := strings.Trim(strings.TrimPrefix(aws.ToString(common.Prefix), prefix), "/"); name != "" {
				names = append(names, name)
			}
		}
		if !aws.ToBool(page.IsTruncated) || aws.ToString(page.NextContinuationToken) == "" {
			return names, nil
		}
		input.ContinuationToken = page.NextContinuationToken
	}
}
