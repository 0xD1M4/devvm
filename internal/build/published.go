package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// devvm's published base is a slim base's root and kernel bundle that CI
// and the co-signer both built, published as a release of its own with an
// index (internal/baseindex) that two of three base keys sign.
// PublishedBases.Newest finds the newest and checks it, and nothing
// downloads its files yet.

// PublishedBases are devvm's published bases, at Env's BaseURL, checked
// with its BaseKeys.
type PublishedBases struct{ *Env }

// The published base's bounds: each request's time, each signature's
// size, and this machine's clock's tolerance.
const (
	publishedTimeout = 2 * time.Minute
	maxPublishedSig  = 4 << 10
	clockSkew        = time.Hour
)

// MaxSnapshotAge is the oldest snapshot devvm takes a published base of,
// which devvm-basebuild holds the index it writes to as well.
const MaxSnapshotAge = 60 * 24 * time.Hour

// Published is the newest published base, checked, and this devvm's
// entry in it: the root it builds and the kernel bundle that root boots.
type Published struct {
	Index  baseindex.Index
	SHA256 string // the index's
	Root   baseindex.Root
	Kernel baseindex.Kernel
}

// A PublishedReason is why devvm doesn't take the newest published base,
// as the local build that stands in says.
type PublishedReason int

const (
	// PublishedUnreachable is an index that couldn't be fetched.
	PublishedUnreachable PublishedReason = iota + 1
	// PublishedRefused is an index or an entry that failed a check.
	PublishedRefused
	// PublishedNone is no base for this devvm: none published, an index of
	// a format it doesn't read, no root for its recipe and features, or no
	// base keys to check one with.
	PublishedNone
	// PublishedOlder is an index whose snapshot is older than this
	// machine's pin, or for a rebuild no newer.
	PublishedOlder
	// PublishedOff is config.toml's base-download turned off.
	PublishedOff
	// PublishedBackend is a backend without the base-download feature.
	PublishedBackend
)

// A PublishedError is why devvm doesn't take the newest published base,
// and what failed.
type PublishedError struct {
	Reason PublishedReason
	Err    error
	// published and pinned are, for PublishedOlder, the index's snapshot
	// and this machine's pin; backend is, for PublishedBackend, its name.
	published, pinned, backend string
}

func (e *PublishedError) Error() string { return e.Err.Error() }
func (e *PublishedError) Unwrap() error { return e.Err }

// pubRefused, pubNone and pubUnreachable are a PublishedError of their
// reason.
func pubRefused(err error) error     { return &PublishedError{Reason: PublishedRefused, Err: err} }
func pubNone(err error) error        { return &PublishedError{Reason: PublishedNone, Err: err} }
func pubUnreachable(err error) error { return &PublishedError{Reason: PublishedUnreachable, Err: err} }

// Newest finds the newest published base at BaseURL and checks
// it, in this order, so no parser reads a byte two signatures don't cover
// but minisign's own and the release's tag: the tag releases/latest goes
// to, base-<serial>; the index and its signatures, each bounded, two of
// three base keys over its raw bytes and one trusted comment for them all
// (minisign.Keys.Verify); its format, read before the rest; its form, its
// subject the comment's and its serial the tag's; its dates, with an
// hour's tolerance for this machine's clock; and, under PublishedLock,
// a serial and a snapshot no lower than this machine accepted, recorded
// then. Last, its snapshot no older than the pin, and the entry of the
// root devvm works out for its snapshot, architecture and features, with
// the kernel whose key devvm works out. A failure is a PublishedError.
func (b PublishedBases) Newest(ctx context.Context) (Published, error) {
	p, err := b.Index(ctx)
	if err != nil {
		return Published{}, err
	}
	if err := b.notOlder(p.Index); err != nil {
		return Published{}, typed(err)
	}
	p, err = b.entry(p)
	return p, typed(err)
}

// Index is Newest's checks of the newest published base's index, up to
// recording its serial: its entries aren't looked for, which a kernel
// alone needs none of (Kernel).
func (b PublishedBases) Index(ctx context.Context) (Published, error) {
	f, err := b.Latest(ctx)
	if err != nil {
		return Published{}, err
	}
	if err := f.Index.Check(b.now(), MaxSnapshotAge, clockSkew); err != nil {
		return Published{}, pubRefused(err)
	}
	sum := sha256.Sum256(f.Data)
	p := Published{Index: f.Index, SHA256: hex.EncodeToString(sum[:])}
	if err := b.accept(ctx, p); err != nil {
		return Published{}, typed(err)
	}
	return p, nil
}

// ErrUnpublished is a BaseURL with no release at all, so no base is
// published there yet.
var ErrUnpublished = errors.New("no base is published")

// Fetched is the newest published base's index as fetched: its release's
// tag, its bytes, each role's signature that's there, and the index they
// vouch for.
type Fetched struct {
	Tag   string
	Data  []byte
	Sigs  map[minisign.Role][]byte
	Index baseindex.Index
}

// Latest is the newest published base's index, under a status line, once
// two of three base keys vouch for its bytes and its form checks out, as
// Index has it first, but no more: its dates aren't checked, and nothing
// is recorded, as devvm-basebuild's plan reads it, which builds when it's
// out of date. A failure is a PublishedError, and with no release at all
// errors.Is finds ErrUnpublished.
func (b PublishedBases) Latest(ctx context.Context) (Fetched, error) {
	keys, err := baseKeys(b.BaseKeys)
	if err != nil {
		return Fetched{}, err
	}
	stop := b.Status(msg.BasePublishedFinding())
	tag, data, sigs, err := b.fetch(ctx)
	stop()
	if err != nil {
		return Fetched{}, err
	}
	i, err := checkIndex(keys, tag, data, sigs)
	if err != nil {
		return Fetched{}, err
	}
	return Fetched{Tag: tag, Data: data, Sigs: sigs, Index: i}, nil
}

// Kernel is p's newest kernel bundle for this devvm's architecture whose
// key devvm works out from its versions and its own copies of the
// bundle's files, with a record that one of p's roots on that
// architecture names it with, which its download is checked against: ok
// is false for none. An entry whose key isn't its versions' is passed
// over, as no download of it could be checked.
func (b PublishedBases) Kernel(p Published) (k baseindex.Kernel, record baseindex.File, ok bool) {
	arch := archOf(b.Arch)
	for _, c := range p.Index.Kernels {
		if c.Arch != arch || ok && !ubuntu.Newer(c.PackageVersion, k.PackageVersion) {
			continue
		}
		bundle, err := image.NewBundle(b.Assets, c.PackageVersion, arch, p.Index.Snapshot, c.Busybox)
		if err != nil || bundle.Key() != c.Key {
			continue
		}
		for _, r := range p.Index.Roots {
			if r.Arch == arch && r.Kernel == c.Key {
				k, record, ok = c, baseindex.FileOf(r.Files, baseindex.RoleRecord), true
				break
			}
		}
	}
	return k, record, ok
}

// typed is err as a PublishedError: as it is when it's one, and refused
// otherwise, such as this machine's own state that can't be read or
// written, so every failure names a reason a fallback can give.
func typed(err error) error {
	if err == nil || errors.As(err, new(*PublishedError)) {
		return err
	}
	return pubRefused(err)
}

// now is Now's time, or this machine's.
func (b PublishedBases) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// fetch finds the newest base's tag and fetches its index and each
// role's signature: a signature that isn't there (404) is none, which
// Verify counts out.
func (b PublishedBases) fetch(ctx context.Context) (string, []byte, map[minisign.Role][]byte, error) {
	c, err := b.client(publishedTimeout)
	if err != nil {
		return "", nil, nil, pubUnreachable(err)
	}
	url := strings.TrimSuffix(b.BaseURL, "/")
	end, err := fetch.Resolve(ctx, c, url+"/releases/latest")
	switch {
	case fetch.Gone(err):
		return "", nil, nil, pubNone(fmt.Errorf("%w at %s: %w", ErrUnpublished, url, err))
	case err != nil:
		return "", nil, nil, pubUnreachable(err)
	}
	_, tag, _ := strings.Cut(end, "/releases/tag/")
	if _, ok := baseindex.ParseTag(tag); !ok {
		return "", nil, nil, pubRefused(fmt.Errorf("%s/releases/latest goes to %s, not a base's release", url, end))
	}
	at := url + "/releases/download/" + tag + "/"
	data, err := fetch.Get(ctx, c, at+baseindex.Name, baseindex.MaxSize)
	if err != nil {
		return "", nil, nil, fetchFailed(err)
	}
	sigs := map[minisign.Role][]byte{}
	for _, r := range minisign.Roles() {
		sig, err := fetch.Get(ctx, c, at+minisign.SigName(baseindex.Name, r), maxPublishedSig)
		switch {
		case fetch.Gone(err):
		case err != nil:
			return "", nil, nil, fetchFailed(err)
		default:
			sigs[r] = sig
		}
	}
	return tag, data, sigs, nil
}

// fetchFailed is a failed fetch of a file a release must hold: refused
// when it's gone or over its bound, as the release is broken, and
// unreachable otherwise.
func fetchFailed(err error) error {
	if fetch.Gone(err) || errors.Is(err, fetch.ErrTooLarge) {
		return pubRefused(err)
	}
	return pubUnreachable(err)
}

// client is a client for the published base as this machine reaches
// GitHub (onHost), HTTPS only, each request within timeout, its body
// included; Client's, a test's, when it's set.
func (b PublishedBases) client(timeout time.Duration) (*fetch.Client, error) {
	if b.publishedClient != nil {
		return b.publishedClient, nil
	}
	c := fetch.NewClient(timeout, fetch.HTTPSOnly)
	return c, onHost(b.Env, c)
}

// baseKeys are pub, the base keys by role, to check an index with: none,
// or ones that aren't three of their own, are PublishedNone.
func baseKeys(pub map[minisign.Role]string) (minisign.Keys, error) {
	if len(pub) == 0 {
		return minisign.Keys{}, pubNone(errors.New("this devvm has no base keys to check one with"))
	}
	keys, err := minisign.NewKeys(minisign.Base, pub)
	if err != nil {
		return minisign.Keys{}, pubNone(fmt.Errorf("this devvm has no base keys: %w", err))
	}
	return keys, nil
}

// CheckPublished checks data, the index of the base release tag, with
// sigs, each role's signature, and pub, the base keys, as Latest checks
// the newest base's once it's fetched (checkIndex), for a copy of one
// that Latest took: devvm-basebuild's index checks the plan's copy again.
// A failure is a PublishedError.
func CheckPublished(pub map[minisign.Role]string, tag string, data []byte, sigs map[minisign.Role][]byte) (baseindex.Index, error) {
	keys, err := baseKeys(pub)
	if err != nil {
		return baseindex.Index{}, err
	}
	return checkIndex(keys, tag, data, sigs)
}

// checkIndex checks data, tag's index, with sigs: two of three of keys
// over its bytes, its format before anything else of it, then its form,
// its fields the signatures' comment's and its serial the tag's.
func checkIndex(keys minisign.Keys, tag string, data []byte, sigs map[minisign.Role][]byte) (baseindex.Index, error) {
	subject, err := keys.Verify(data, sigs)
	if err != nil {
		return baseindex.Index{}, pubRefused(fmt.Errorf("%s's %s: %w", tag, baseindex.Name, err))
	}
	i, err := baseindex.Parse(data)
	switch {
	case errors.Is(err, baseindex.ErrFormat):
		return baseindex.Index{}, pubNone(fmt.Errorf("%s's %w", tag, err))
	case err != nil:
		return baseindex.Index{}, pubRefused(err)
	}
	if i.Subject() != subject {
		return baseindex.Index{}, pubRefused(fmt.Errorf("%s's %s is %q, but its signatures say %q", tag, baseindex.Name, i.Subject(), subject))
	}
	if baseindex.Tag(i.Serial) != tag {
		return baseindex.Index{}, pubRefused(fmt.Errorf("%s's %s has the serial %d", tag, baseindex.Name, i.Serial))
	}
	return i, nil
}

// accept records p's index as accepted, under PublishedLock, unless its
// serial or snapshot is lower than what this machine accepted, or it's
// another index of the serial it accepted. It records the serial and the
// index, not the snapshot, which only a download whose record's dates
// checked out against Ubuntu's signatures raises (took): an index's claim
// of a snapshot is only the index's until then. A record that can't be
// read refuses every index, naming it, as reading it as none would let an
// older base back in.
func (b PublishedBases) accept(ctx context.Context, p Published) error {
	unlock, err := b.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	was, err := state.ReadPublished(b.Dirs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return pubRefused(fmt.Errorf("%w: remove it to accept the newest published base again", err))
	case p.Index.Serial < was.Serial:
		return pubRefused(fmt.Errorf("%s's serial is below %d, the highest this machine accepted, so it's an older base replayed", baseindex.Tag(p.Index.Serial), was.Serial))
	case p.Index.Serial == was.Serial && p.SHA256 != was.Index:
		return pubRefused(fmt.Errorf("%s's index isn't the one this machine accepted for that serial", baseindex.Tag(p.Index.Serial)))
	case p.Index.Snapshot < was.Snapshot:
		return pubRefused(fmt.Errorf("%s's snapshot %s is older than %s, the newest this machine accepted", baseindex.Tag(p.Index.Serial), p.Index.Snapshot, was.Snapshot))
	}
	return state.WritePublished(b.Dirs, state.Published{Serial: p.Index.Serial, Snapshot: was.Snapshot, Index: p.SHA256, Read: b.now()})
}

// took raises the snapshot this machine accepted to snapshot, a
// download's, once its record checked out, under PublishedLock; never
// lower, and nothing when no index is recorded.
func (b PublishedBases) took(ctx context.Context, snapshot string) error {
	unlock, err := b.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	was, err := state.ReadPublished(b.Dirs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil || was.Snapshot >= snapshot:
		return err
	}
	was.Snapshot = snapshot
	return state.WritePublished(b.Dirs, was)
}

// lock holds PublishedLock, showing the wait.
func (b PublishedBases) lock(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(b.Dirs.ImageLocks(), 0o700); err != nil {
		return nil, err
	}
	return platform.LockFile(ctx, b.Dirs.PublishedLock(), msg.Waiting(b.Status, msg.BasePublishedWaiting()))
}

// notOlder refuses an index whose snapshot is older than this machine's
// pin: a base never takes this machine back to an older snapshot.
func (b PublishedBases) notOlder(i baseindex.Index) error {
	pin, err := state.ReadSnapshotPin(b.Dirs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case i.Snapshot < pin.Time:
		return &PublishedError{
			Reason: PublishedOlder, published: i.Snapshot, pinned: pin.Time,
			Err: fmt.Errorf("%s's snapshot %s is older than this machine's, %s", baseindex.Tag(i.Serial), i.Snapshot, pin.Time),
		}
	}
	return nil
}

// newerThanPin refuses i for a rebuild unless its snapshot is newer than
// this machine's pin (PublishedOlder): the same snapshot gives the same
// base, which a rebuild doesn't want.
func (b PublishedBases) newerThanPin(i baseindex.Index) error {
	pin, err := state.ReadSnapshotPin(b.Dirs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case i.Snapshot <= pin.Time:
		return &PublishedError{
			Reason: PublishedOlder, published: i.Snapshot, pinned: pin.Time,
			Err: fmt.Errorf("%s's snapshot %s is no newer than this machine's, %s", baseindex.Tag(i.Serial), i.Snapshot, pin.Time),
		}
	}
	return nil
}

// entry is p with this devvm's entry: the root whose key it works out
// for the index's snapshot, its architecture and its chosen features, and
// the kernel bundle that root boots, whose key it works out from the
// entry's versions and its own copies of the bundle's files.
func (b PublishedBases) entry(p Published) (Published, error) {
	i, arch := p.Index, archOf(b.Arch)
	key, err := b.rootKeyAt(i.Snapshot)
	if err != nil {
		return Published{}, err
	}
	r, k, ok := i.Entry(key, arch)
	if !ok {
		return Published{}, pubNone(fmt.Errorf("%s has no root %s on %s, this devvm's with its features", baseindex.Tag(i.Serial), key, arch))
	}
	bundle, err := image.NewBundle(b.Assets, k.PackageVersion, arch, i.Snapshot, k.Busybox)
	if err != nil {
		return Published{}, err
	}
	if bundle.Key() != k.Key {
		return Published{}, pubRefused(fmt.Errorf("%s's kernel %s on %s isn't the bundle of its versions, %s", baseindex.Tag(i.Serial), k.Key, arch, bundle.Key()))
	}
	p.Root, p.Kernel = r, k
	return p, nil
}

// rootKeyAt is the key of the root this devvm builds at the snapshot of
// time at (image.RootInput), with its chosen features, for its
// architecture.
func (b PublishedBases) rootKeyAt(at string) (string, error) {
	features, err := b.chosenFeatures()
	if err != nil {
		return "", err
	}
	p, err := slimRecipe{b.Env}.plan(planned{Input: image.Input{Image: image.Base}}, inputs{features: features, snapshot: at})
	return p.Root, err
}
