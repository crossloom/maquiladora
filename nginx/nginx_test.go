//go:build linux

package nginx

import (
	"testing"

	"github.com/crossloom/maquiladora/internal/servertest"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

func make(s maquiladora.Site) (maquiladora.Config, error) { return Config(s) }

func TestServer(t *testing.T) { servertest.Run(t, "nginx", make) }

func TestOdd(t *testing.T) {
	values := []string{"a b", `q"uo'te`, `back\\slash\`, "semi;colon", "# hash", "{brace}", "<tag>", `\"`, "'", "tab\there"}
	servertest.Odd(t, "nginx", make, values, func(c maquiladora.Config, value string) {
		c.(*Conf).Server.Add("add_header", "X-Odd", value)
	})
}
