package basebuild

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/safefile"
)

// maxSecretKey is the most of a secret key's file sign reads: minisign's
// is two lines, under 300 bytes.
const maxSecretKey = 4 << 10

// sign signs the index at o.index with CI's base key, read from stdin, a
// minisign secret key with no password, as minisign -S -t would, with
// the trusted comment devvm-base and the index's subject, and writes CI's
// signature beside it. The key is read into memory alone, never a file,
// and the signature must check out with o.ciKey, the CI base key
// devvm-basebuild was built with (packaging/keys/base-ci.pub), so a wrong
// key fails here, not at the co-signer; nothing is written then.
func (o opts) sign(stdin io.Reader) error {
	if o.ciKey == "" {
		return errors.New("this devvm-basebuild has no CI base key built in, packaging/keys/base-ci.pub, to check its signature with: " +
			"make the base keys first (docs/content/docs/contributing/github-setup.md, step 1)")
	}
	pub, err := minisign.ParsePublicKey(o.ciKey)
	if err != nil {
		return err
	}
	data, err := safefile.Read(o.index, baseindex.MaxSize, safefile.Opts{})
	if err != nil {
		return err
	}
	i, err := baseindex.Parse(data)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxSecretKey))
	if err != nil {
		return err
	}
	key, err := minisign.ParseSecretKey(raw)
	clear(raw)
	if err != nil {
		return fmt.Errorf("the key on standard input: %w", err)
	}
	comment := minisign.Base.Comment(i.Subject())
	sig, err := key.Sign(data, comment)
	if err != nil {
		return err
	}
	if err := pub.Check(data, sig, comment); err != nil {
		return fmt.Errorf("the key on standard input isn't CI's base key, packaging/keys/base-ci.pub's: %w", err)
	}
	name := filepath.Join(filepath.Dir(o.index), minisign.SigName(filepath.Base(o.index), minisign.CI))
	if err := writeNew(name, sig); err != nil {
		return err
	}
	o.logf("%s, signed as %s", name, comment)
	return nil
}
