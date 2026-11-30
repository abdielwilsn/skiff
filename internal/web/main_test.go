package web

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"

	"skiff/internal/laravel"
)

// Tests never depend on real DNS (site pages check for Cloudflare).
func TestMain(m *testing.M) {
	laravel.LookupIP = func(context.Context, string) ([]net.IP, error) { return nil, errors.New("no DNS in tests") }
	os.Exit(m.Run())
}
