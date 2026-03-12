# Maintainer: Chen Gour-Arie <chen@gourarie.com>
pkgname=overkill
pkgver=1.0.0
pkgrel=1
pkgdesc='Ephemeral browser in a disposable QEMU/KVM virtual machine'
arch=('x86_64' 'aarch64')
url='https://github.com/gourarie/overkill'
license=('MIT')
depends=('qemu-system-x86' 'qemu-img' 'freerdp' 'libx11' 'xorg-xprop')
optdepends=('virt-viewer: SPICE display backend')
makedepends=('go' 'libx11' 'pkg-config')
source=("$pkgname-$pkgver.tar.gz")
sha256sums=('SKIP')

build() {
    cd "$srcdir/$pkgname-$pkgver"
    export CGO_ENABLED=1
    export GOFLAGS='-buildmode=pie -trimpath'
    export GOPATH="$srcdir/gopath"
    go build -ldflags '-linkmode=external -s -w' -o overkill .
}

package() {
    cd "$srcdir/$pkgname-$pkgver"
    install -Dm755 overkill "$pkgdir/usr/bin/overkill"
    install -Dm644 LICENSE "$pkgdir/usr/share/licenses/$pkgname/LICENSE"
    install -Dm644 assets/overkill.svg "$pkgdir/usr/share/icons/hicolor/scalable/apps/overkill.svg"
    install -Dm644 assets/overkill.desktop "$pkgdir/usr/share/applications/overkill.desktop"
}
