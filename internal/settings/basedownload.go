package settings

import "github.com/devvmhq/devvm/internal/paths"

// KeyBaseDownload is config.toml's switch for downloading devvm's
// published base in place of building base on this machine.
const KeyBaseDownload = "base-download"

// BaseDownload reports whether devvm downloads its published base when
// base is to be made: unless config.toml's base-download is false, as for
// a company that allows only images built on its own machines. No command
// saves it, and devvm setup doesn't ask.
func BaseDownload(d paths.Dirs) (bool, error) {
	cf, err := decodeConfig(d.ConfigFile())
	if err != nil {
		return false, err
	}
	return cf.BaseDownload.v != "false", nil
}
