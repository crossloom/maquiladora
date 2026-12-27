<div align="center">

<img src="asset/logo.svg" alt="maquiladora logo" width="125">

<a href="https://count.owenewans.org/crossloom/maquiladora?plain&notitle"><img src="https://count.owenewans.org/crossloom/maquiladora?plain&notitle" alt="repository stats"></a>

</div>

## what

go api to web servers and reverse proxies for [crossloom](https://github.com/crossloom/crossloom) transports. the server takes the tls port and shows a site, the paths of the transport go to its unix sockets. nginx, haproxy, caddy and apache httpd are downloaded, configured, started and stopped by the library, on linux. details in [man](man)

```go
ln, err := maquiladora.Listen("/run/x/stream.sock", "nobody")
if err != nil {
	return err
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
	return err
}
conf.HTTP.Add("keepalive_timeout", "75s") // any directive of nginx
srv, err := maquiladora.Start(ctx, conf)
```

## road

- [x] nginx, haproxy, caddy, apache httpd
- [x] static builds for linux amd64 and arm64
- [ ] openlitespeed
- [ ] http/3 in the common site config

## license

[the unlicense](license)
