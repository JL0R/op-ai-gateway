// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package conda

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// errNotListed: the held repodata of the subdir does not list the package
// file (or no repodata of it exists upstream). Answered with a plain 404.
var errNotListed = errors.New("conda: package not listed in the repodata")

var (
	// errBadRepodata: the repodata is not a JSON object of the expected
	// shape.
	errBadRepodata = errors.New("conda: repodata is not a repodata object")
	// errValueTooLarge: one token or value of the repodata (a record, a
	// string) is longer than maxValueBytes.
	errValueTooLarge = errors.New("conda: repodata value too large")
	// errTooManyPackages: the repodata lists more packages than all indexes
	// together may hold.
	errTooManyPackages = errors.New("conda: repodata lists too many packages")
)

// maxValueBytes bounds what the JSON decoder buffers of one token or value
// (a package record is about 1 KiB), so the parse's memory does not follow
// the decompressed size. It is a variable only so a test can lower it; such
// a test must not run in parallel.
var maxValueBytes int64 = 4 << 20

// testHookRead, when set (tests), runs before a build reads the stored
// repodata. A test that sets it must not run in parallel.
var testHookRead func()

// testHookMetaStream, when set (tests), answers heldRepodata's upstream
// variant requests in place of env.MetaStream, so a test can make one
// variant fail as an over-bound document does. A test that sets it must not
// run in parallel.
var testHookMetaStream func(env mirror.Env, ctx context.Context, key, upstream string, h http.Header, ttl time.Duration) (mirror.Stream, error)

// indexVariants are the repodata documents an index is built from, in the
// order they are looked for (never current_repodata.json, which lists only
// the latest builds).
var indexVariants = [...]string{"repodata.json.zst", "repodata.json", "repodata.json.bz2"}

// pair is one indexed package file: the FNV-1a 64 hash of its name and its
// SHA-256 (40 bytes; the name itself is not kept).
type pair struct {
	hash uint64
	sum  [32]byte
}

// index is the package files of one subdir's repodata, sorted by name hash.
// A name's hash never changes, so an index stays usable after its repodata
// is refreshed: what it lists, the newer repodata lists with the same sum
// (a package file is immutable once published).
type index struct {
	entries []pair
}

// find returns the SHA-256 the index lists for the file name; false when it
// lists none (a nil index lists nothing).
func (ix *index) find(name string) ([32]byte, bool) {
	if ix == nil {
		return [32]byte{}, false
	}
	h := hashName(name)
	i, ok := slices.BinarySearchFunc(ix.entries, h, func(p pair, h uint64) int { return cmp.Compare(p.hash, h) })
	if !ok {
		return [32]byte{}, false
	}
	return ix.entries[i].sum, true
}

// hashName is the FNV-1a 64 hash of a file name. It is a variable only so a
// test can force collisions; such a test must not run in parallel.
var hashName = func(name string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := range len(name) {
		h ^= uint64(name[i])
		h *= prime64
	}
	return h
}

// state is what an adapter keeps across its handlers (one per source and
// origin, and the fills' peer handlers): the indexes by (source, subdir),
// each valid for the repodata SHA-256 it was built from, and the builds
// running.
type state struct {
	indexes *mirror.LRU[*index]
	log     *slog.Logger
	// maxEntries is the indexes' bound, and the most package records one
	// repodata may list to be indexed.
	maxEntries int

	mu      sync.Mutex
	flights map[flightKey]*buildFlight
	// warnedBase and warnedSize hold the sources warned about an
	// info.base_url and about a repodata over maxEntries.
	warnedBase, warnedSize sync.Map
	// builds counts the indexes built from a stored repodata (tests).
	builds atomic.Int64
}

type flightKey struct{ source, subdir string }

// buildFlight is one running build of the index of a (source, subdir) from
// the repodata with SHA-256 sha; idx and err are set before done is closed
// (idx nil when the repodata could not be read).
type buildFlight struct {
	sha  string
	done chan struct{}
	idx  *index
	err  error
}

// newState returns a state whose indexes hold at most maxEntries pairs in
// all, least recently used index first out.
func newState(maxEntries int) *state {
	return &state{
		indexes:    mirror.NewLRU[*index](maxEntries, func(ix *index) int { return max(1, len(ix.entries)) }),
		log:        slog.Default(),
		maxEntries: maxEntries,
		flights:    map[flightKey]*buildFlight{},
	}
}

// lookup returns the SHA-256 (hex) the repodata of subdir lists for the
// package file fn:
//
//  1. the index held for (source, subdir), whatever repodata it was built
//     from, when it lists fn;
//  2. else the held repodata (heldRepodata: .zst, else plain, else .bz2),
//     fetched when none is held;
//  3. an index built from it when the held one was built from other content
//     (or there is none);
//  4. when that does not list fn and the repodata is older than its TTL, the
//     repodata refreshed (MetaStream: offline the stale copy, no request)
//     and, when its SHA-256 changed, the index rebuilt once.
//
// errNotListed when none lists fn; ErrMissOffline when there is no
// repodata to judge by and internet is off (also when the stored copy went
// away before the build could read it).
func (h *handler) lookup(ctx context.Context, subdir, fn string) (string, error) {
	idx, from, ok := h.st.indexes.GetAny(h.env.Source.Name, subdir)
	if sum, found := idx.find(fn); ok && found {
		return hex.EncodeToString(sum[:]), nil
	}
	key, upstream, e, err := h.heldRepodata(ctx, subdir)
	if err != nil {
		return "", err
	}
	if !ok || e.SHA256 != from {
		if idx, err = h.st.build(ctx, h.env, subdir, key, upstream, e); errors.Is(err, mirror.ErrMissOffline) {
			return "", err
		}
		if sum, found := idx.find(fn); found {
			return hex.EncodeToString(sum[:]), nil
		}
	}
	if !h.env.Cache.Fresh(e, repodataTTL) {
		if sum, found := h.refreshedIndex(ctx, subdir, key, upstream, e).find(fn); found {
			return hex.EncodeToString(sum[:]), nil
		}
	}
	return "", errNotListed
}

// heldRepodata returns the key, upstream URL and entry of the first held
// repodata variant of subdir (Env.LocalMeta, so a fill's refetch handler
// reads what the store holds); none held, the first variant MetaStream
// gets, each asked only after the previous one's upstream 404 (or 410) or
// its refusal as over the metadata bound (mirror.ErrMetaTooLarge: a plain
// repodata.json too large to hold whose .bz2 fits). Any other failure ends
// the search with its error.
func (h *handler) heldRepodata(ctx context.Context, subdir string) (key, upstream string, e store.Entry, err error) {
	prefix := h.channel + "/" + subdir + "/"
	for _, v := range indexVariants {
		if e, ok := h.env.LocalMeta(prefix + v); ok {
			return prefix + v, h.base + subdir + "/" + v, e, nil
		}
	}
	metaStream := mirror.Env.MetaStream
	if testHookMetaStream != nil {
		metaStream = testHookMetaStream
	}
	for _, v := range indexVariants {
		key, upstream = prefix+v, h.base+subdir+"/"+v
		s, err := metaStream(h.env, ctx, key, upstream, nil, repodataTTL)
		if isNotFound(err) || errors.Is(err, mirror.ErrMetaTooLarge) {
			continue
		}
		if err != nil {
			return "", "", store.Entry{}, err
		}
		e, ok := mirror.StreamEntry(s)
		_ = s.Close()
		if !ok {
			return "", "", store.Entry{}, fmt.Errorf("%w: the repodata is not stored", mirror.ErrUpstream)
		}
		return key, upstream, e, nil
	}
	return "", "", store.Entry{}, errNotListed
}

// refreshedIndex refreshes the repodata key held as e through MetaStream
// and returns the index of the refreshed copy when its SHA-256 differs from
// e's; nil otherwise (unchanged, offline, a failed refresh).
func (h *handler) refreshedIndex(ctx context.Context, subdir, key, upstream string, e store.Entry) *index {
	s, err := h.env.MetaStream(ctx, key, upstream, nil, repodataTTL)
	if err != nil {
		return nil
	}
	ne, ok := mirror.StreamEntry(s)
	_ = s.Close()
	if !ok || ne.SHA256 == e.SHA256 {
		return nil
	}
	idx, _ := h.st.build(ctx, h.env, subdir, key, upstream, ne)
	return idx
}

// build returns the index of subdir built from the repodata stored under
// key as e: the one kept for e's SHA-256, else built now, one build per
// (source, subdir) at a time (a caller wanting another SHA-256 waits for
// the running build, then looks again). Nil when the repodata could not be
// read, with ErrMissOffline when the stored copy went away and internet is
// off (or ctx's error when it ended while waiting).
func (s *state) build(ctx context.Context, env mirror.Env, subdir, key, upstream string, e store.Entry) (*index, error) {
	k := flightKey{env.Source.Name, subdir}
	for {
		s.mu.Lock()
		if idx, ok := s.indexes.Get(k.source, k.subdir, e.SHA256); ok {
			s.mu.Unlock()
			return idx, nil
		}
		fl := s.flights[k]
		if fl == nil {
			fl = &buildFlight{sha: e.SHA256, done: make(chan struct{})}
			s.flights[k] = fl
			s.mu.Unlock()
			s.lead(ctx, env, fl, k, key, upstream, e)
			return fl.idx, fl.err
		}
		s.mu.Unlock()
		select {
		case <-fl.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if fl.sha == e.SHA256 {
			return fl.idx, fl.err
		}
	}
}

// lead runs the build of fl, not cancelled by the caller leaving (its
// waiters still want the index), and keeps the index under the SHA-256 of
// the content it was built from (the entry may have been replaced since
// the lookup saw it).
func (s *state) lead(ctx context.Context, env mirror.Env, fl *buildFlight, k flightKey, key, upstream string, e store.Entry) {
	defer func() {
		s.mu.Lock()
		delete(s.flights, k)
		s.mu.Unlock()
		close(fl.done)
	}()
	var sha string
	fl.idx, sha, fl.err = s.read(context.WithoutCancel(ctx), env, k.subdir, key, upstream, e)
	if fl.idx != nil {
		s.indexes.Put(k.source, k.subdir, sha, fl.idx)
	}
}

// read builds the index of the repodata stored under key (looked up as e)
// and returns it with the SHA-256 of the entry it read. A stored copy that
// went away is nil (not kept; ErrMissOffline when internet is off). One
// that does not parse, or lists more packages than the indexes may hold, is
// kept as an empty index, so it is not parsed again while its entry stays
// the same (fail closed: it lists nothing).
func (s *state) read(ctx context.Context, env mirror.Env, subdir, key, upstream string, e store.Entry) (*index, string, error) {
	if testHookRead != nil {
		testHookRead()
	}
	stream, err := env.Cache.ArtifactChecked(ctx, env.Source, key, upstream, mirror.Check{SHA256: e.SHA256}, env.Origin)
	if err != nil {
		s.log.Debug("mirror: conda repodata not readable", "source", env.Source.Name, "subdir", subdir, "error", mirror.PathFree(err))
		if errors.Is(err, mirror.ErrMissOffline) {
			return nil, "", err
		}
		return nil, "", nil
	}
	defer stream.Close()
	held, ok := mirror.StreamEntry(stream)
	if !ok {
		return nil, "", nil // a download in flight: the stored copy went away
	}
	s.builds.Add(1)
	idx, err := s.parse(env.Source.Name, subdir, key, stream)
	switch {
	case errors.Is(err, errTooManyPackages):
		if _, warned := s.warnedSize.LoadOrStore(env.Source.Name, true); !warned {
			s.log.Warn("mirror: conda repodata lists more packages than the mirror indexes; its packages are not served",
				"source", env.Source.Name, "subdir", subdir, "max", s.maxEntries)
		}
		idx = &index{}
	case err != nil:
		s.log.Warn("mirror: conda repodata not parsed; its packages are not served", "source", env.Source.Name, "subdir", subdir, "error", mirror.PathFree(err, errBadRepodata, errValueTooLarge, errTooLarge))
		idx = &index{}
	}
	return idx, held.SHA256, nil
}

// parse reads the repodata named name (its extension tells the
// compression) of source's subdir into an index, warning once per source
// about an info.base_url (not supported: the mirror does not rewrite
// repodata) and once per index about names dropped for a hash collision.
func (s *state) parse(source, subdir, name string, r io.Reader) (*index, error) {
	dr, release, err := decompress(name, r, maxDecompressed)
	if err != nil {
		return nil, err
	}
	defer release()
	pairs, baseURL, err := readRepodata(dr, s.maxEntries)
	if err != nil {
		return nil, err
	}
	if baseURL {
		if _, warned := s.warnedBase.LoadOrStore(source, true); !warned {
			s.log.Warn("mirror: conda repodata names a base_url, which the mirror does not support", "source", source)
		}
	}
	idx, dropped := newIndex(pairs)
	if dropped > 0 {
		s.log.Warn("mirror: conda repodata lists file names whose hashes collide; they are not served", "source", source, "subdir", subdir, "dropped", dropped)
	}
	return idx, nil
}

// newIndex sorts pairs by hash into an index. Equal hashes with one sum (a
// name listed twice) keep one pair; equal hashes with different sums are
// all dropped (fail closed: not listed), and counted.
func newIndex(pairs []pair) (*index, int) {
	slices.SortFunc(pairs, func(a, b pair) int {
		if c := cmp.Compare(a.hash, b.hash); c != 0 {
			return c
		}
		return bytes.Compare(a.sum[:], b.sum[:])
	})
	out, dropped := pairs[:0], 0
	for i := 0; i < len(pairs); {
		j, same := i+1, true
		for ; j < len(pairs) && pairs[j].hash == pairs[i].hash; j++ {
			same = same && pairs[j].sum == pairs[i].sum
		}
		if same {
			out = append(out, pairs[i])
		} else {
			dropped += j - i
		}
		i = j
	}
	return &index{entries: slices.Clone(out)}, dropped
}

// budgetReader hands the decoder bytes up to limit, which the parse moves
// ahead before every read of a token or value; beyond it errValueTooLarge.
type budgetReader struct {
	r        io.Reader
	n, limit int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	left := b.limit - b.n
	if left <= 0 {
		return 0, errValueTooLarge
	}
	if int64(len(p)) > left {
		p = p[:left]
	}
	n, err := b.r.Read(p)
	b.n += int64(n)
	return n, err
}

// repodataDecoder is a json.Decoder that may read at most maxValueBytes
// past what it consumed, so it never buffers more of one token or value
// (json.Decoder keeps a whole value in memory, growing by doubling).
type repodataDecoder struct {
	dec *json.Decoder
	br  *budgetReader
}

func newRepodataDecoder(r io.Reader) *repodataDecoder {
	br := &budgetReader{r: r}
	return &repodataDecoder{dec: json.NewDecoder(br), br: br}
}

func (d *repodataDecoder) allow() { d.br.limit = d.dec.InputOffset() + maxValueBytes }

func (d *repodataDecoder) Token() (json.Token, error) {
	d.allow()
	return d.dec.Token()
}

func (d *repodataDecoder) Decode(v any) error {
	d.allow()
	return d.dec.Decode(v)
}

func (d *repodataDecoder) More() bool {
	d.allow()
	return d.dec.More()
}

// readRepodata streams a repodata object: the (name hash, sum) pairs of
// "packages" and "packages.conda" (errTooManyPackages beyond maxPairs), and
// whether "info" names a base_url; every other member is skipped without
// being kept.
func readRepodata(r io.Reader, maxPairs int) ([]pair, bool, error) {
	dec := newRepodataDecoder(r)
	if err := expectDelim(dec, '{'); err != nil {
		return nil, false, err
	}
	var (
		pairs   []pair
		baseURL bool
	)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false, err
		}
		switch tok {
		case "packages", "packages.conda":
			pairs, err = readPackages(dec, pairs, maxPairs)
		case "info":
			var named bool
			named, err = readInfo(dec)
			baseURL = baseURL || named
		default:
			err = skipValue(dec)
		}
		if err != nil {
			return nil, false, err
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return nil, false, err
	}
	return pairs, baseURL, nil
}

// readPackages appends the pairs of a packages object (file name to
// record) to pairs, failing with errTooManyPackages once more than maxPairs
// are listed. A record that is not an object or has no 64-hex sha256 is
// skipped.
func readPackages(dec *repodataDecoder, pairs []pair, maxPairs int) ([]pair, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return nil, err
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := tok.(string)
		var rec struct {
			SHA256 string `json:"sha256"`
		}
		if err := dec.Decode(&rec); err != nil {
			var te *json.UnmarshalTypeError
			if !errors.As(err, &te) {
				return nil, err
			}
			continue // the value was read; it is not a usable record
		}
		sum, ok := parseSum(rec.SHA256)
		if !ok {
			continue
		}
		if len(pairs) >= maxPairs {
			return nil, errTooManyPackages
		}
		pairs = append(pairs, pair{hash: hashName(name), sum: sum})
	}
	return pairs, expectDelim(dec, '}')
}

// readInfo reads the info member and reports whether it names a non-empty
// base_url (CEP-15).
func readInfo(dec *repodataDecoder) (bool, error) {
	var info struct {
		BaseURL *string `json:"base_url"`
	}
	if err := dec.Decode(&info); err != nil {
		var te *json.UnmarshalTypeError
		if !errors.As(err, &te) {
			return false, err
		}
	}
	return info.BaseURL != nil && *info.BaseURL != "", nil
}

// parseSum decodes a 64-digit hex SHA-256 (either case).
func parseSum(s string) ([32]byte, bool) {
	var sum [32]byte
	if len(s) != 2*len(sum) {
		return sum, false
	}
	if _, err := hex.Decode(sum[:], []byte(s)); err != nil {
		return sum, false
	}
	return sum, true
}

// skipValue reads the next JSON value token by token without keeping it.
func skipValue(dec *repodataDecoder) error {
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

// expectDelim reads the next token, which must be d.
func expectDelim(dec *repodataDecoder, d json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != d {
		return errBadRepodata
	}
	return nil
}
