package maquiladora_test

import (
	"context"
	"net"

	"github.com/crossloom/maquiladora/nginx"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

// the one in the readme
func Example() {
	listen := func(ctx context.Context) (net.Listener, *maquiladora.Server, error) {
		ln, err := maquiladora.Listen("/run/x/stream.sock", "nobody")
		if err != nil {
			return nil, nil, err
		}
		conf, err := nginx.Config(maquiladora.Site{
			Listen: ":443",
			Cert:   "/etc/x/cert.pem",
			Key:    "/etc/x/key.pem",
			Root:   "/srv/www", // what everyone else sees
			User:   "nobody",
			Routes: []maquiladora.Route{
				{Path: "/api/stream", Socket: "/run/x/stream.sock", Proto: maquiladora.H2C},
			},
		})
		if err != nil {
			return nil, nil, err
		}
		conf.HTTP.Add("keepalive_timeout", "75s") // any directive of nginx
		srv, err := maquiladora.Start(ctx, conf)
		return ln, srv, err
	}
	_ = listen
}
