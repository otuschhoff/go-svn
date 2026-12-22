package fsfs

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const maxPackedRevpropBytes = 64 << 20

//nolint:gochecknoglobals // process-wide sync.Pool reusing zlib readers for packed revprops
var revpropZlibReaderPool = sync.Pool{}

// ChangeRevisionProp sets or deletes a revision property under the write lock.
// Unless dontCare is set, oldValue must match; nil means the property must be absent.
func (filesystem *FS) ChangeRevisionProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	if name == "" {
		return svn.NewError(svn.ErrIncorrectParams, svn.ErrIncorrectParams.Error()+": empty revision property name")
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		properties, err := filesystem.RevisionProps(ctx, revision)
		if err != nil {
			return err
		}
		actual, found := properties[name]
		if !dontCare && (oldValue == nil && found || oldValue != nil && (!found || !bytes.Equal(actual, oldValue))) {
			return svn.NewError(svn.ErrFSPropBasevalueMismatch, svn.ErrFSPropBasevalueMismatch.Error()+": "+name)
		}
		if value == nil {
			delete(properties, name)
		} else {
			properties[name] = append([]byte(nil), value...)
		}
		return filesystem.writeRevisionProps(revision, properties)
	})
}

func (filesystem *FS) writeRevisionProps(revision svn.Revnum, properties svn.Props) error {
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
	packed, err := svnio.ReadFile(filename)
	if err != nil {
		return err
	}
	start, values, err := filesystem.decodeRevpropPack(packed, revision)
	if err != nil {
		return err
	}
	index := int(int64(revision) - start)
	values = slices.Clone(values)
	values[index] = encoded.Bytes()
	return filesystem.writeRevpropPack(filename, manifest, start, values, index)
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
	manifest, err := svnio.ReadFile(filepath.Join(packDirectory, "manifest"))
	if err != nil {
		return "", nil, svn.Wrap(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: %s", svn.ErrFSCorruptRevpropManifest, err), err)
	}
	files := strings.Fields(string(manifest))
	firstPacked := shard * filesystem.format.ShardSize
	if firstPacked == 0 {
		firstPacked = 1
	}
	index := int64(revision) - firstPacked
	if index < 0 || index >= int64(len(files)) {
		return "", nil, svn.NewError(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: revision %d is missing", svn.ErrFSCorruptRevpropManifest, revision))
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

func (filesystem *FS) decodeRevpropPack(packed []byte, revision svn.Revnum) (int64, [][]byte, error) {
	// Unlike immutable revisions these may change externally. Key by the
	// exact on-disk content digest, not just a revision or manifest filename.
	cache := &filesystem.revprops
	var digest [sha256.Size]byte
	if cache.budget > 0 {
		digest = sha256.Sum256(packed)
		if p, ok := cache.get(digest); ok && int64(revision) >= p.start && int64(revision)-p.start < int64(len(p.values)) {
			return p.start, p.values, nil
		}
	}
	data, err := decodePackedString(packed)
	if err != nil {
		return 0, nil, err
	}
	start, values, err := parseRevpropPack(data, revision)
	if err == nil && cache.budget > 0 {
		cache.put(digest, propPack{start, values}, 256+sha256.Size+cap(data)+24*len(values))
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
		return writeFileAtomic(name, encodeRevpropPack(start, values), 0o444)
	}
	dir, old := filepath.Dir(name), filepath.Base(name)
	_, suffix, _ := strings.Cut(old, ".")
	tag, err := strconv.ParseUint(suffix, 10, 63)
	if err != nil || tag == 1<<63-1 {
		return svn.ErrFSCorruptRevpropManifest
	}
	offset, err := filesystem.revpropManifestOffset(manifest, old, start, len(values))
	if err != nil {
		return err
	}
	from := 0
	for _, end := range ends {
		if from == end {
			continue
		}
		first := start + int64(from)
		file := fmt.Sprintf("%d.%d", first, tag+1)
		if slices.Contains(manifest, file) {
			return svn.ErrFSCorruptRevpropManifest
		}
		if err := writeFileAtomic(filepath.Join(dir, file), encodeRevpropPack(first, values[from:end]), 0o444); err != nil {
			return err
		}
		for i := from; i < end; i++ {
			manifest[offset+i] = file
		}
		from = end
	}
	if err := writeFileAtomic(filepath.Join(dir, "manifest"), []byte(strings.Join(manifest, "\n")+"\n"), 0o444); err != nil {
		return err
	}
	return removeIfExists(name)
}

// A split may replace only the contiguous run of manifest entries for the old pack.
func (filesystem *FS) revpropManifestOffset(manifest []string, old string, start int64, count int) (int, error) {
	shard := filesystem.format.ShardSize
	offset := int(start - max(1, start/shard*shard))
	if offset < 0 || offset+count > len(manifest) {
		return 0, svn.ErrFSCorruptRevpropManifest
	}
	for i, file := range manifest {
		if (file == old) != (i >= offset && i < offset+count) {
			return 0, svn.ErrFSCorruptRevpropManifest
		}
	}
	return offset, nil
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
	data := result.Bytes()
	return append(encodePackedUint(uint64(len(data))), data...)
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

// RevisionProps reads a revision's properties from its loose file or current pack.
func (filesystem *FS) RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if revision < 0 || revision > youngest {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("%s: revision %d", svn.ErrFSNoSuchRevision, revision))
	}
	data, err := filesystem.revisionPropData(revision)
	if err != nil {
		return nil, err
	}
	properties, err := hashfile.Read(bytes.NewReader(data))
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("%s: revision %d properties: %s", svn.ErrFSCorrupt, revision, err), err)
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
		code, retries := svn.ErrFSNoSuchRevision, 1
		if manifest != nil {
			code, retries = svn.ErrFSPackedRevpropReadFailure, 9
		}
		data, err := svnio.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) && attempt < retries {
			continue
		}
		if err != nil {
			return nil, svn.Wrap(code, fmt.Sprintf("%s: %s", code, err), err)
		}
		if manifest == nil {
			return data, nil
		}
		start, values, err := filesystem.decodeRevpropPack(data, revision)
		if err != nil {
			return nil, err
		}
		return values[int64(revision)-start], nil
	}
}

func packedRevpropError(detail string) error {
	return svn.NewError(svn.ErrFSPackedRevpropReadFailure, svn.ErrFSPackedRevpropReadFailure.Error()+": "+detail)
}

func decodePackedString(data []byte) ([]byte, error) {
	reader := bytes.NewReader(data)
	length, err := readPackedUint(reader)
	if err != nil || length > maxPackedRevpropBytes || length > uint64(len(data))*1024 {
		return nil, packedRevpropError("invalid packed revprop length")
	}
	origLen := int(length)
	payload := data[len(data)-reader.Len():]
	if len(payload) == origLen {
		return payload, nil
	}
	return inflatePackedRevprops(payload, origLen)
}

func inflatePackedRevprops(payload []byte, origLen int) ([]byte, error) {
	payloadReader := bytes.NewReader(payload)
	var compressed io.ReadCloser
	if pooled, ok := revpropZlibReaderPool.Get().(io.ReadCloser); ok && pooled != nil {
		resetter, isResetter := pooled.(zlib.Resetter)
		if isResetter && resetter.Reset(payloadReader, nil) == nil {
			compressed = pooled
		} else {
			revpropZlibReaderPool.Put(pooled)
		}
	}
	if compressed == nil {
		var err error
		compressed, err = zlib.NewReader(payloadReader)
		if err != nil {
			return nil, svn.Wrap(svn.ErrFSPackedRevpropReadFailure, fmt.Sprintf("%s: invalid compressed packed revprops: %s", svn.ErrFSPackedRevpropReadFailure, err), err)
		}
	}
	result := make([]byte, origLen)
	_, readErr := io.ReadFull(compressed, result)
	var extra [1]byte
	extraN, extraErr := compressed.Read(extra[:])
	closeErr := compressed.Close()
	revpropZlibReaderPool.Put(compressed)
	if readErr != nil || closeErr != nil || extraN > 0 || (extraErr != nil && !errors.Is(extraErr, io.EOF)) {
		return nil, packedRevpropError("packed revprop size mismatch")
	}
	return result, nil
}

var (
	errInvalidPackedInteger  = errors.New("invalid packed integer")
	errPackedIntegerOverflow = errors.New("packed integer overflow")
)

func readPackedUint(reader *bytes.Reader) (uint64, error) {
	var value uint64
	for count := 0; count < 10; count++ {
		current, err := reader.ReadByte()
		if err != nil || value > ^uint64(0)>>7 {
			return 0, errInvalidPackedInteger
		}
		value = value<<7 | uint64(current&0x7f)
		if current&0x80 == 0 {
			return value, nil
		}
	}
	return 0, errPackedIntegerOverflow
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
		return 0, nil, packedRevpropError("invalid packed revprop revision range")
	}
	if count > int64(len(data)) {
		return 0, nil, packedRevpropError("invalid packed revprop count")
	}
	sizes := make([]int, count)
	var total int
	for index := range sizes {
		rawSize, readErr := readContainerNumber(reader)
		if readErr != nil || rawSize < 0 || rawSize > math.MaxInt32 {
			return 0, nil, packedRevpropError("invalid packed revprop size")
		}
		n := int(rawSize)
		if n > len(data)-total {
			return 0, nil, packedRevpropError("invalid packed revprop size")
		}
		sizes[index] = n
		total += n
	}
	separator, err := reader.ReadByte()
	if err != nil || separator != '\n' {
		return 0, nil, packedRevpropError("missing packed revprop header separator")
	}
	offset := len(data) - raw.Len() - reader.Buffered()
	if len(data)-offset != total {
		return 0, nil, svn.ErrFSPackedRevpropReadFailure
	}
	values := make([][]byte, count)
	for i, n := range sizes {
		values[i] = data[offset : offset+n]
		offset += n
	}
	return start, values, nil
}

func readContainerNumber(reader *bufio.Reader) (int64, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return 0, packedRevpropError("truncated packed revprop header")
	}
	value, err := strconv.ParseInt(strings.TrimSuffix(line, "\n"), 10, 64)
	if err != nil {
		return 0, packedRevpropError("invalid packed revprop number")
	}
	return value, nil
}
