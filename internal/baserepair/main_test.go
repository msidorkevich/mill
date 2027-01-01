package baserepair

import (
	"os"
	"testing"

	"github.com/msidorkevich/mill/internal/storetest"
)

func TestMain(m *testing.M) {
	storetest.UseTemplate()
	os.Exit(m.Run())
}
