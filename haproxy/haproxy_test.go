//go:build linux

package haproxy

import (
	"testing"

	"github.com/crossloom/maquiladora/internal/servertest"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

func make(s maquiladora.Site) (maquiladora.Config, error) { return Config(s) }

func TestServer(t *testing.T) { servertest.Run(t, "haproxy", make) }

func TestOdd(t *testing.T) {
	values := []string{"a b", `q"uo'te`, `back\\slash\`, "semi;colon", "# hash", "{brace}", "<tag>", `\"`, "'", "tab\there", "$HOME", "${HOME}"}
	servertest.Odd(t, "haproxy", make, values, func(c maquiladora.Config, value string) {
		// % starts a variable in this keyword, which is not about quotes
		c.(*Conf).Frontend.Add("http-after-response", "set-header", "X-Odd", value)
	})
}
