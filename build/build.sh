#!/bin/sh
# static binaries of the servers for the releases of this repository:
#	build/build.sh nginx haproxy httpd
# leaves dist/<name>-<version>-linux-<arch>.tar.gz and, for haproxy, the
# sources its license asks for. runs on alpine with
#	apk add build-base linux-headers perl pkgconf
# WORK keeps sources and libraries between runs, JOBS limits make
set -eu

here=$(cd "$(dirname "$0")" && pwd)
dist=$(dirname "$here")/dist
work=${WORK:-$(mktemp -d)}
jobs=${JOBS:-$(nproc)}
out=$work/out
mkdir -p "$dist" "$work/src" "$out"

case $(uname -m) in
x86_64) arch=amd64 openssl=linux-x86_64 ;;
aarch64) arch=arm64 openssl=linux-aarch64 ;;
*) echo "no build for $(uname -m)" >&2; exit 1 ;;
esac

hard="-O2 -fPIC -fstack-protector-strong -fstack-clash-protection -D_FORTIFY_SOURCE=2 -Wformat -Werror=format-security"
export PKG_CONFIG_PATH="$out/lib/pkgconfig" PATH="$out/bin:$PATH"

# a failed step ends the script; show what it was
log=
trap '[ -z "$log" ] || tail -n 40 "$log" >&2' EXIT
logged() {
	log=$work/$1.log
	"build_$1" >"$log" 2>&1
	log=
}

version() { awk -v n="$1" '$1 == n { print $2 }' "$here/versions"; }

# file name of the source, downloaded and checked
source_of() {
	set -- $(awk -v n="$1" '$1 == n { print $3, $4 }' "$here/versions")
	file=$work/src/${1##*/}
	[ -f "$file" ] || wget -q -O "$file" "$1"
	echo "$2  $file" | sha256sum -c - >&2
	echo "$file"
}

# enters a fresh source tree
unpack() {
	file=$(source_of "$1")
	rm -rf "$work/$1"
	mkdir "$work/$1"
	tar xzf "$file" -C "$work/$1" --strip-components 1
	cd "$work/$1"
}

# a library is built once per WORK and version
library() {
	name=$1
	stamp=$out/$name-$(version "$name")
	[ -f "$stamp" ] && return
	echo "== $name $(version "$name")"
	unpack "$name"
	logged "$name"
	touch "$stamp"
}

build_openssl() {
	./Configure "$openssl" no-shared no-tests no-docs no-apps no-module no-legacy \
		--prefix="$out" --libdir=lib --openssldir=/etc/ssl $hard
	make -j"$jobs" build_libs
	make install_dev
}
build_zlib() {
	CFLAGS=$hard ./configure --static --prefix="$out"
	make -j"$jobs" libz.a
	make install
}
build_pcre2() { autotools --enable-jit; }
build_expat() { autotools --without-docbook --without-tests --without-examples --without-xmlwf; }
build_nghttp2() { autotools --enable-lib-only; }
autotools() {
	./configure --prefix="$out" --libdir="$out/lib" --disable-shared --enable-static CFLAGS="$hard" "$@"
	make -j"$jobs"
	make install
}

build_nginx() {
	./configure --prefix=/etc/nginx --user=nobody --group=nobody \
		--with-cc-opt="$hard -I$out/include" --with-ld-opt="-static-pie -L$out/lib" \
		--with-threads --with-file-aio --with-pcre-jit \
		--with-http_ssl_module --with-http_v2_module --with-http_v3_module \
		--with-http_addition_module --with-http_auth_request_module \
		--with-http_gunzip_module --with-http_gzip_static_module \
		--with-http_random_index_module --with-http_realip_module \
		--with-http_secure_link_module --with-http_slice_module \
		--with-http_stub_status_module --with-http_sub_module \
		--with-stream --with-stream_ssl_module --with-stream_ssl_preread_module \
		--with-stream_realip_module
	make -j"$jobs"
	cp objs/nginx "$work/nginx.bin"
}

build_haproxy() {
	# USE_BACKTRACE exports the symbols, which breaks thread-local ones in a
	# static-pie
	make -j"$jobs" haproxy TARGET=linux-musl CPU_CFLAGS="$hard" \
		USE_OPENSSL=1 USE_QUIC=1 USE_PROMEX=1 USE_SLZ=1 USE_BACKTRACE= \
		USE_PCRE2=1 USE_PCRE2_JIT=1 PCRE2_INC="$out/include" PCRE2_LIB="$out/lib" \
		SSL_INC="$out/include" SSL_LIB="$out/lib" LDFLAGS="-static-pie"
	cp haproxy "$work/haproxy.bin"
}

build_httpd() {
	for lib in apr apr-util; do
		mkdir "srclib/$lib"
		tar xzf "$(source_of "$lib")" -C "srclib/$lib" --strip-components 1
	done
	./configure --prefix=/etc/httpd --with-included-apr --with-mpm=event \
		--with-expat="$out" --with-ssl="$out" --with-nghttp2="$out" --with-z="$out" \
		--with-pcre="$out/bin/pcre2-config" --without-crypto --without-ldap \
		--disable-shared --disable-so --enable-modules=none \
		--enable-mods-static="$(cat "$here/httpd.modules" | tr '\n' ' ')" \
		CFLAGS="$hard" LDFLAGS="-L$out/lib" LIBS="-lpthread"
	make -j"$jobs" LDFLAGS="-L$out/lib -all-static"
	cp httpd "$work/httpd.bin"
}

pack() {
	name=$1
	shift
	dir=$work/pack/$name
	rm -rf "$dir"
	mkdir -p "$dir/licenses"
	strip -o "$dir/$name" "$work/$name.bin"
	for part in "$name" "$@"; do
		from=$work/$part
		[ -d "$from" ] || from=$work/$name/srclib/$part
		for text in LICENSE LICENSE.txt LICENCE.md LICENCE COPYING NOTICE; do
			[ ! -f "$from/$text" ] || cp "$from/$text" "$dir/licenses/$part-$text"
		done
	done
	if readelf -ld "$dir/$name" | grep -qE 'INTERP|NEEDED'; then
		echo "$name is not static" >&2
		exit 1
	fi
	"$dir/$name" -v
	tar cf - -C "$dir" "$name" licenses | gzip -9n >"$dist/$name-$(version "$name")-linux-$arch.tar.gz"
}

for server in "$@"; do
	case $server in
	nginx | haproxy | httpd) ;;
	*) echo "unknown server $server" >&2; exit 1 ;;
	esac
	libraries=$(awk -v n="$server" '$1 == n { gsub(",", " ", $5); print $5 }' "$here/versions")
	for lib in $libraries; do
		case $lib in
		apr*) ;; # built by httpd
		*) library "$lib" ;;
		esac
	done
	echo "== $server $(version "$server")"
	unpack "$server"
	logged "$server"
	pack "$server" $libraries
	if [ "$server" = haproxy ]; then
		for part in haproxy $libraries; do cp "$(source_of "$part")" "$dist/"; done
	fi
done
ls -l "$dist"
