//go:build linux

package caddy

import (
	"testing"

	"github.com/crossloom/maquiladora/internal/servertest"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

func make(s maquiladora.Site) (maquiladora.Config, error) { return Config(s) }

func TestServer(t *testing.T) { servertest.Run(t, "caddy", make) }

func TestOdd(t *testing.T) {
	values := []string{"a b", `q"uo'te`, `back\\slash\`, "semi;colon", "# hash", "{brace}", "<tag>", `\"`, "'", "tab\there", "$HOME"}
	servertest.Odd(t, "caddy", make, values, func(c maquiladora.Config, value string) {
		if err := c.(*Conf).Set(Site+"/routes/3/handle/0", map[string]any{
			"handler": "static_response",
			"headers": map[string]any{"X-Odd": []string{value}},
		}); err != nil {
			t.Error(err)
		}
	})
}
