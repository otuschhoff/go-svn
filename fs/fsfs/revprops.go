package fsfs

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func (filesystem *FS) ChangeRevisionProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	if name == "" {
		return fmt.Errorf("%w: empty revision property name", svn.ErrIncorrectParams)
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		youngest, err := filesystem.YoungestRevision(ctx)
		if err != nil {
			return err
		}
		if revision < 0 || revision > youngest {
			return fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, revision)
		}
		properties, err := filesystem.RevisionProps(ctx, revision)
		if err != nil {
			return err
		}
		actual, found := properties[name]
		if !dontCare && (oldValue == nil && found || oldValue != nil && (!found || !bytes.Equal(actual, oldValue))) {
			return fmt.Errorf("%w: %s", svn.ErrFSPropBasevalueMismatch, name)
		}
		if value == nil {
			delete(properties, name)
		} else {
			properties[name] = append([]byte(nil), value...)
		}
		var encoded bytes.Buffer
		if err := hashfile.Write(&encoded, properties); err != nil {
			return err
		}
		filename, manifest, err := filesystem.revpropPath(revision)
		if err != nil {
			return err
		}
		if manifest == nil {
			return writeFileAtomic(filename, encoded.Bytes(), 0o444)
		}
		start, values, err := filesystem.readRevpropPack(filename, revision)
		if err != nil {
			return err
		}
		index := int(int64(revision) - start)
		values = slices.Clone(values)
		values[index] = encoded.Bytes()
		return filesystem.writeRevpropPack(filename, manifest, start, values, index)
	})
}

func (filesystem *FS) revpropPath(revision svn.Revnum) (string, []string, error) {
	base := filepath.Join(filesystem.path, "db", "revprops")
	if filesystem.format.Layout == LayoutLinear {
		return filepath.Join(base, strconv.FormatInt(int64(revision), 10)), nil, nil
	}
	shard := int64(revision) / filesystem.format.ShardSize
	minimum := int64(0)
	if filesystem.format.Number >= 6 {
		var err error
		minimum, err = readNumber(filepath.Join(filesystem.path, "db", "min-unpacked-rev"))
		if err != nil {
			return "", nil, err
		}
	}
	if revision == 0 || int64(revision) >= minimum {
		return filepath.Join(base, strconv.FormatInt(shard, 10), strconv.FormatInt(int64(revision), 10)), nil, nil
	}
	packDirectory := filepath.Join(base, strconv.FormatInt(shard, 10)+".pack")
	manifest, err := os.ReadFile(filepath.Join(packDirectory, "manifest"))
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", svn.ErrFSCorruptRevpropManifest, err)
	}
	files := strings.Fields(string(manifest))
	firstPacked := shard * filesystem.format.ShardSize
	if firstPacked == 0 {
		firstPacked = 1
	}
	index := int64(revision) - firstPacked
	if index < 0 || index >= int64(len(files)) {
		return "", nil, fmt.Errorf("%w: revision %d is missing", svn.ErrFSCorruptRevpropManifest, revision)
	}
	for _, file := range files {
		first, tag, _ := strings.Cut(file, ".")
		if _, err := strconv.ParseUint(first, 10, 63); err != nil {
			return "", nil, svn.ErrFSCorruptRevpropManifest
		}
		if _, err := strconv.ParseUint(tag, 10, 63); err != nil {
			return "", nil, svn.ErrFSCorruptRevpropManifest
		}
	}
	return filepath.Join(packDirectory, files[index]), files, nil
}

type propPack struct {
	start  int64
	values [][]byte
}

func (filesystem *FS) readRevpropPack(name string, revision svn.Revnum) (int64, [][]byte, error) {
	packed, err := os.ReadFile(name)
	if err != nil {
		return 0, nil, err
	}
	// Unlike immutable revisions these may change externally. Key by the
	// exact on-disk generation, not just a revision or manifest filename.
	cache := &filesystem.revprops
	if cache.budget > 0 {
		if p, ok := cache.get(string(packed)); ok && int64(revision) >= p.start && int64(revision)-p.start < int64(len(p.values)) {
			return p.start, p.values, nil
		}
	}
	data, err := decodePackedString(packed)
	if err != nil {
		return 0, nil, err
	}
	start, values, err := parseRevpropPack(data, revision)
	if err == nil && cache.budget > 0 {
		cache.put(string(packed), propPack{start, values}, 256+len(packed)+cap(data)+24*len(values))
	}
	return start, values, err
}

// revprops.c:write_packed_revprop balances two packs, isolating an oversized edit.
func packEnds(values [][]byte, changed int, limit int64) []int {
	const overhead = 21 // SVN_INT64_BUFFER_SIZE
	total := int64((len(values) + 2) * overhead)
	for _, v := range values {
		total += int64(len(v))
	}
	if total < limit || len(values) == 1 {
		return []int{len(values)}
	}
	left, right := int64(2*overhead), int64(2*overhead)
	i, j := 0, len(values)-1
	for i <= j {
		if left+int64(len(values[i])) < right+int64(len(values[j])) {
			left += int64(len(values[i])) + overhead
			i++
		} else {
			right += int64(len(values[j])) + overhead
			j--
		}
	}
	if left > limit || right > limit {
		return []int{changed, changed + 1, len(values)}
	}
	return []int{i, len(values)}
}

func (filesystem *FS) writeRevpropPack(name string, manifest []string, start int64, values [][]byte, changed int) error {
	ends := packEnds(values, changed, filesystem.config.RevPropPackSize)
	if len(ends) == 1 {
		return writeFileAtomic(name, encodeRevpropPack(start, values), 0444)
	}
	dir, old := filepath.Dir(name), filepath.Base(name)
	_, suffix, _ := strings.Cut(old, ".")
	tag, err := strconv.ParseUint(suffix, 10, 63)
	if err != nil || tag == 1<<63-1 {
		return svn.ErrFSCorruptRevpropManifest
	}
	shard := filesystem.format.ShardSize
	offset := int(start - max(1, start/shard*shard))
	if offset < 0 || offset+len(values) > len(manifest) {
		return svn.ErrFSCorruptRevpropManifest
	}
	for i, file := range manifest {
		if (file == old) != (i >= offset && i < offset+len(values)) {
			return svn.ErrFSCorruptRevpropManifest
		}
	}
	from := 0
	for _, end := range ends {
		if from == end {
			continue
		}
		first := start + int64(from)
		file := fmt.Sprintf("%d.%d", first, tag+1)
		for _, current := range manifest {
			if current == file {
				return svn.ErrFSCorruptRevpropManifest
			}
		}
		if err := writeFileAtomic(filepath.Join(dir, file), encodeRevpropPack(first, values[from:end]), 0444); err != nil {
			return err
		}
		for i := from; i < end; i++ {
			manifest[offset+i] = file
		}
		from = end
	}
	if err := writeFileAtomic(filepath.Join(dir, "manifest"), []byte(strings.Join(manifest, "\n")+"\n"), 0444); err != nil {
		return err
	}
	return removeIfExists(name)
}

func encodeRevpropPack(start int64, values [][]byte) []byte {
	var result bytes.Buffer
	fmt.Fprintf(&result, "%d\n%d\n", start, len(values))
	for _, v := range values {
		fmt.Fprintf(&result, "%d\n", len(v))
	}
	result.WriteByte('\n')
	for _, v := range values {
		result.Write(v)
	}
	return append(encodePackedUint(uint64(result.Len())), result.Bytes()...)
}

func encodePackedUint(value uint64) []byte {
	var encoded [10]byte
	index := len(encoded)
	index--
	encoded[index] = byte(value & 0x7f)
	for value >>= 7; value != 0; value >>= 7 {
		index--
		encoded[index] = byte(value&0x7f) | 0x80
	}
	return encoded[index:]
}

func (filesystem *FS) RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if revision < 0 || revision > youngest {
		return nil, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, revision)
	}
	data, err := filesystem.revisionPropData(revision)
	if err != nil {
		return nil, err
	}
	properties, err := hashfile.Read(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: revision %d properties: %v", svn.ErrFSCorrupt, revision, err)
	}
	return properties, nil
}

func (filesystem *FS) revisionPropData(revision svn.Revnum) ([]byte, error) {
	// A concurrent split may unlink the file selected by the previous manifest.
	for attempt := 0; ; attempt++ {
		name, manifest, err := filesystem.revpropPath(revision)
		if err != nil {
			return nil, err
		}
		if manifest == nil {
			data, err := os.ReadFile(name)
			if errors.Is(err, os.ErrNotExist) && attempt == 0 {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("%w: %v", svn.ErrFSNoSuchRevision, err)
			}
			return data, nil
		}
		start, values, err := filesystem.readRevpropPack(name, revision)
		if errors.Is(err, os.ErrNotExist) && attempt < 9 {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", svn.ErrFSPackedRevpropReadFailure, err)
		}
		return values[int64(revision)-start], nil
	}
}

func decodePackedString(data []byte) ([]byte, error) {
	reader := bytes.NewReader(data)
	length, err := readPackedUint(reader)
	if err != nil || length > uint64(^uint(0)>>1) || length > uint64(len(data))*1024 {
		return nil, fmt.Errorf("%w: invalid packed revprop length", svn.ErrFSPackedRevpropReadFailure)
	}
	payload := data[len(data)-reader.Len():]
	if uint64(len(payload)) == length {
		return payload, nil
	}
	compressed, err := zlib.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid compressed packed revprops: %v", svn.ErrFSPackedRevpropReadFailure, err)
	}
	defer compressed.Close()
	result, err := io.ReadAll(io.LimitReader(compressed, int64(length)+1))
	if err != nil || uint64(len(result)) != length {
		return nil, fmt.Errorf("%w: packed revprop size mismatch", svn.ErrFSPackedRevpropReadFailure)
	}
	return result, nil
}

func readPackedUint(reader *bytes.Reader) (uint64, error) {
	var value uint64
	for count := 0; count < 10; count++ {
		current, err := reader.ReadByte()
		if err != nil || value > ^uint64(0)>>7 {
			return 0, fmt.Errorf("invalid packed integer")
		}
		value = value<<7 | uint64(current&0x7f)
		if current&0x80 == 0 {
			return value, nil
		}
	}
	return 0, fmt.Errorf("packed integer overflow")
}

func parseRevpropPack(data []byte, revision svn.Revnum) (int64, [][]byte, error) {
	raw := bytes.NewReader(data)
	reader := bufio.NewReader(raw)
	start, err := readContainerNumber(reader)
	if err != nil {
		return 0, nil, err
	}
	count, err := readContainerNumber(reader)
	if err != nil || start < 1 || count <= 0 || revision < svn.Revnum(start) || revision >= svn.Revnum(start+count) {
		return 0, nil, fmt.Errorf("%w: invalid packed revprop revision range", svn.ErrFSPackedRevpropReadFailure)
	}
	if count > int64(len(data)) {
		return 0, nil, fmt.Errorf("%w: invalid packed revprop count", svn.ErrFSPackedRevpropReadFailure)
	}
	sizes := make([]int64, count)
	var total int64
	for index := range sizes {
		sizes[index], err = readContainerNumber(reader)
		if err != nil || sizes[index] < 0 || total > int64(len(data))-sizes[index] {
			return 0, nil, fmt.Errorf("%w: invalid packed revprop size", svn.ErrFSPackedRevpropReadFailure)
		}
		total += sizes[index]
	}
	separator, err := reader.ReadByte()
	if err != nil || separator != '\n' {
		return 0, nil, fmt.Errorf("%w: missing packed revprop header separator", svn.ErrFSPackedRevpropReadFailure)
	}
	offset := len(data) - raw.Len() - reader.Buffered()
	if int64(len(data)-offset) != total {
		return 0, nil, svn.ErrFSPackedRevpropReadFailure
	}
	values := make([][]byte, count)
	for i, n := range sizes {
		values[i] = data[offset : offset+int(n)]
		offset += int(n)
	}
	return start, values, nil
}

func readContainerNumber(reader *bufio.Reader) (int64, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return 0, fmt.Errorf("%w: truncated packed revprop header", svn.ErrFSPackedRevpropReadFailure)
	}
	value, err := strconv.ParseInt(strings.TrimSuffix(line, "\n"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid packed revprop number", svn.ErrFSPackedRevpropReadFailure)
	}
	return value, nil
}
