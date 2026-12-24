package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// redirectTransport sends every request to host over plain HTTP, whatever host
// and scheme it was addressed to. It points a stock whatsmeow client, which has
// no endpoint setting, at a local server.
type redirectTransport struct{ host string }

func (r redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	out.URL.Host = r.host
	out.Host = r.host
	return http.DefaultTransport.RoundTrip(out)
}

// redirectSocket makes cli open its WhatsApp websocket on host, both before
// pairing and once logged in.
func redirectSocket(cli *whatsmeow.Client, host string) {
	client := &http.Client{Transport: redirectTransport{host: host}}
	cli.SetPreLoginHTTPClient(client)
	cli.SetWebsocketHTTPClient(client)
}

// TestRedirectSocketReachesLocalServer needs no Barback: it checks that the
// websocket handshake of an unpaired and of a paired client arrives at the local
// server. The server refuses the upgrade, so Connect must fail.
func TestRedirectSocketReachesLocalServer(t *testing.T) {
	paired := types.NewJID("15550000001", types.DefaultUserServer)
	for name, device := range map[string]*store.Device{
		"before pairing": {},
		"logged in":      {ID: &paired},
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan *http.Request, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case got <- r:
				default:
				}
				w.WriteHeader(http.StatusTeapot)
			}))
			defer srv.Close()
			target, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}

			cli := whatsmeow.NewClient(device, waLog.Noop)
			cli.EnableAutoReconnect = false
			redirectSocket(cli, target.Host)
			if err := cli.Connect(); err == nil {
				cli.Disconnect()
				t.Fatal("connect succeeded although the server refused the upgrade")
			}
			select {
			case r := <-got:
				if r.URL.Path != "/ws/chat" || r.Header.Get("Upgrade") != "websocket" {
					t.Fatalf("got %s with Upgrade %q, want a websocket request for /ws/chat", r.URL.Path, r.Header.Get("Upgrade"))
				}
				if origin := r.Header.Get("Origin"); origin != "https://web.whatsapp.com" {
					t.Fatalf("origin = %q", origin)
				}
			default:
				t.Fatal("the websocket request did not reach the local server")
			}
		})
	}
}
