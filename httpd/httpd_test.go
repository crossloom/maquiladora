//go:build linux

package httpd

import (
	"testing"

	"github.com/crossloom/maquiladora/internal/servertest"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

func make(s maquiladora.Site) (maquiladora.Config, error) { return Config(s) }

func TestServer(t *testing.T) { servertest.Run(t, "httpd", make) }

func TestOdd(t *testing.T) {
	// Header itself makes one of two backslashes
	values := []string{"a b", `q"uo'te`, `back\slash\`, "semi;colon", "# hash", "{brace}", "<tag>", `\"`, "'", "tab\there"}
	servertest.Odd(t, "httpd", make, values, func(c maquiladora.Config, value string) {
		c.(*Conf).Host.Add("Header", "set", "X-Odd", value)
	})
}
