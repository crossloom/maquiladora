package httpd

// from conf/mime.types of nginx, without office documents and old players
var mimeTypes = [][2]string{
	{"text/html", "html htm shtml"},
	{"text/css", "css"},
	{"text/xml", "xml"},
	{"text/plain", "txt"},
	{"image/gif", "gif"},
	{"image/jpeg", "jpeg jpg"},
	{"image/avif", "avif"},
	{"image/png", "png"},
	{"image/svg+xml", "svg svgz"},
	{"image/webp", "webp"},
	{"image/x-icon", "ico"},
	{"application/javascript", "js"},
	{"application/atom+xml", "atom"},
	{"application/rss+xml", "rss"},
	{"application/json", "json"},
	{"application/pdf", "pdf"},
	{"application/wasm", "wasm"},
	{"application/zip", "zip"},
	{"font/woff", "woff"},
	{"font/woff2", "woff2"},
	{"audio/mpeg", "mp3"},
	{"audio/ogg", "ogg"},
	{"video/mp4", "mp4"},
	{"video/webm", "webm"},
}
