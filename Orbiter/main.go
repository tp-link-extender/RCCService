// The Orbiter is the one service on the RCC machine. It runs gameservers (2013 Studio processes and RCC jobs) and renders for the Site, and relays their traffic. Its wire contract is docs/src/content/docs/design/orbiter-contract.md in the MercuryCore repository
package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	c "github.com/TwiN/go-color"
	"github.com/caddyserver/certmagic"
	env "github.com/joho/godotenv"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	// httpIdleTimeout closes idle keep-alive connections that aren't carrying a status stream
	httpIdleTimeout = 60 * time.Second

	// maxHTTPHeaderBytes bounds request headers on the Orbiter's listeners
	maxHTTPHeaderBytes = 64 << 10
)

// certLogger is certmagic's logger, with timestamps in Log's format instead of certmagic's default epoch-float encoding, which is how its lines otherwise stand out from every other Orbiter line
func certLogger(w io.Writer) *zap.Logger {
	encConfig := zap.NewProductionEncoderConfig()
	encConfig.EncodeTime = zapcore.TimeEncoderOfLayout(logTimeFormat)

	return zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(encConfig), zapcore.AddSync(w), zap.InfoLevel))
}

// newHTTPServer wraps a handler with a header deadline, idle timeout and header size cap, so a slow or idle client can't hold a connection open forever. There's no read body or write deadline, as large pings/render scripts can be slow to arrive and status streams stay open for as long as a server is starting
func newHTTPServer(h http.Handler) *http.Server {
	return {
		Handler: h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: httpIdleTimeout,
		MaxHeaderBytes: maxHTTPHeaderBytes,
	}
}

// servePublic serves the browsers' status streams. In dev it's plain HTTP on :64992; in production it's gs.{DOMAIN} on 443, with certificates from certmagic
func servePublic(o *orbiter, cfg config) {
	if cfg.Dev {
		Log(c.InCyan("~ Public status server is up on " + publicAddr + " ~"))

		srv := newHTTPServer(o.publicMux())
		srv.Addr = publicAddr

		Fatal(srv.ListenAndServe(), "Failed to start public status server.")

		return
	}

	Log(c.InCyan("~ Public status server is up on port 443 ~"))

	gsDomain := "gs." + cfg.Domain
	certmagic.Default.Logger = certLogger(os.Stdout)

	if err := certmagic.HTTPS({gsDomain}, o.publicMux()); err != nil {
		Log(c.InRed("Failed to start public status server with HTTPS: " + err.Error()))
	}
}

func main() {
	Log(c.InYellow("Loading environment variables..."))
	Fatal(env.Load(".env"), "Failed to load environment variables. Please place them in a .env file in the current directory.")

	cfg, err := loadConfig(os.LookupEnv)

	Fatal(err, "Invalid configuration.")
	Log(c.InYellow("Checking for gameserver files..."))

	ver, err := LoadFromSetup(cfg.SetupDomain)

	Fatal(err, c.InRed("Failed to load necessary gameserver files from Setup domain."))

	Fatal(quietStudioStores(versionPathStart+ver), "Could not secure Studio DataStore logging.")

	o := newOrbiter(cfg, ver)

	setFatalCleanup(o.shutdown)

	signals := make(chan os.Signal, 1)

	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	go func() {
		sig := <-signals

		Log(c.InYellow("Received " + sig.String() + ", shutting down gameservers and RCC instances..."))
		o.shutdown()
		os.Exit(0)
	}()

	// bind both internal listeners before spawning RCC instances, so a bind failure doesn't leave orphaned instances behind
	loopback, err := net.Listen("tcp", loopbackAddr)

	Fatal(err, "Failed to bind the loopback listener on "+loopbackAddr+".")

	private, err := net.Listen("tcp", cfg.PrivateAddr)

	Fatal(err, "Failed to bind the Site listener on "+cfg.PrivateAddr+".")

	// only once the ports are bound, as they show that no other Orbiter is running and using these files
	removeLeftovers(studioLeftovers)
	Log(c.InPurple("Starting RCCService..."))

	err = o.pool.start()

	// a signal during startup kills the instance being waited for; its handler exits once everything has stopped
	if o.pool.stopped() {
		select {}
	}

	Fatal(err, "RCCService took too long to start.")

	go servePublic(o, cfg)
	go func() {
		Fatal(newHTTPServer(o.loopbackMux()).Serve(loopback), "The loopback listener stopped.")
	}()

	Log(c.InGreen("~ Orbiter is up: Site on " + cfg.PrivateAddr + ", RCC and Studio on " + loopbackAddr + " ~"))
	Fatal(newHTTPServer(o.privateMux()).Serve(private), "The Site listener stopped.")
}
