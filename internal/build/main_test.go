package build

import (
	"testing"

	"github.com/devvmhq/devvm/internal/leaktest"
)

// A download starts goroutines (fetched.fetchAll), which end with it.
func TestMain(m *testing.M) { leaktest.Main(m) }
