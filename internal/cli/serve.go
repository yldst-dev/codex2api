package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"codex-gateway/internal/admin"
	"codex-gateway/internal/buildinfo"
	"codex-gateway/internal/codexversion"
	"codex-gateway/internal/config"
	"codex-gateway/internal/gateway"
	"codex-gateway/internal/oauth"
	"codex-gateway/internal/telegram"
	"codex-gateway/internal/update"
)

func (a *app) serve() error {
	gw := &gateway.Gateway{Tokens: a.tokens, Keys: a.keys}
	runner := &gateway.Runner{Handler: gw.Handler()}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = runner.Shutdown(shutCtx)
	}()
	codex := &codexversion.Watcher{Store: a.store}
	go codex.Run(ctx)
	oauthClient := oauth.NewClient("")
	updClient := update.NewClient()
	tgClient := telegram.NewClient("")
	tgNotifier := &telegram.Notifier{Store: a.store, Client: tgClient}
	a.tokens.OnAutoRefresh = tgNotifier.NotifyAutoRefresh
	tgBot := &telegram.Bot{
		Store:       a.store,
		Client:      tgClient,
		Tokens:      a.tokens,
		OAuth:       oauthClient,
		Keys:        a.keys,
		Updates:     updClient,
		GatewayAddr: runner.Addr,
		Version:     buildinfo.Version,
	}
	bgCtx, stopBg := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	bgStarted := false
	startBackground := func() {
		bgStarted = true
		bgWG.Add(2)
		go func() {
			defer bgWG.Done()
			a.tokens.RunAutoRefresh(bgCtx)
		}()
		go func() {
			defer bgWG.Done()
			tgBot.Run(bgCtx)
		}()
	}
	stopAndWaitBackground := func() {
		stopBg()
		if bgStarted {
			bgWG.Wait()
		}
	}
	defer stopAndWaitBackground()

	exe, mode := a.updateMode()
	restart := make(chan struct{}, 1)
	if a.cfg.AdminListen == "" {
		tgBot.Updater = &admin.Server{
			DataDir:    a.cfg.DataDir,
			Version:    buildinfo.Version,
			Updates:    updClient,
			UpdateMode: mode,
			Executable: exe,
			Restart: func() {
				select {
				case restart <- struct{}{}:
				default:
				}
			},
		}
		if err := runner.Start(a.cfg.Listen); err != nil {
			return err
		}
		startBackground()
		fmt.Fprintf(a.err, "Listening on %s\nAdmin page is off.\n", a.cfg.Listen)
		select {
		case <-ctx.Done():
			return nil
		case <-restart:
			stopAndWaitBackground()
			return a.reexec(runner, exe)
		}
	}

	access, err := config.ParseAdminAllow(a.cfg.AdminAllow)
	if err != nil {
		return err
	}
	if err := config.ValidateAdminListen(a.cfg.AdminListen, access); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", a.cfg.AdminListen)
	if err != nil {
		return fmt.Errorf("admin page: %w", err)
	}
	if err := runner.Start(a.cfg.Listen); err != nil {
		fmt.Fprintf(a.err, "Gateway could not listen on %s: %v\nChange the listen address on the admin page.\n", a.cfg.Listen, err)
	} else {
		fmt.Fprintf(a.err, "Listening on %s\n", a.cfg.Listen)
	}
	fmt.Fprintf(a.err, "Admin page on http://%s\n", a.cfg.AdminListen)
	if access.Open() {
		fmt.Fprintf(a.err, "Admin page accepts clients from %s over plain HTTP. Use it only on a network you trust.\n", access)
	}
	token, err := admin.EnsureSetupToken(ctx, a.store, a.cfg.DataDir)
	if err != nil {
		_ = ln.Close()
		return err
	}
	if token != "" {
		a.printSetupHint(token)
	}
	adminCtx, cancelAdmin := context.WithCancel(ctx)
	defer cancelAdmin()
	srv := &admin.Server{
		Store:            a.store,
		Tokens:           a.tokens,
		Keys:             a.keys,
		Gateway:          runner,
		OAuth:            oauthClient,
		DataDir:          a.cfg.DataDir,
		Listen:           a.cfg.Listen,
		ListenLocked:     a.cfg.ListenLocked,
		AdminListen:      a.cfg.AdminListen,
		Access:           access,
		Version:          buildinfo.Version,
		Codex:            codex,
		Telegram:         tgClient,
		OnTelegramChange: tgBot.NotifyConfigChanged,
		Updates:          updClient,
		UpdateMode:       mode,
		Executable:       exe,
		Restart: func() {
			select {
			case restart <- struct{}{}:
			default:
			}
			cancelAdmin()
		},
	}
	tgBot.Updater = srv
	startBackground()
	if err := srv.Serve(adminCtx, ln); err != nil {
		return err
	}
	select {
	case <-restart:
		stopAndWaitBackground()
		return a.reexec(runner, exe)
	default:
		return nil
	}
}

func (a *app) updateMode() (string, string) {
	exe, err := update.Executable()
	if err != nil {
		return "", ""
	}
	if os.Getenv(config.EnvUpdater) == admin.UpdateModeSystemd {
		_ = os.Remove(filepath.Join(a.cfg.DataDir, admin.UpdateRequestFile))
		return exe, admin.UpdateModeSystemd
	}
	if update.Writable(filepath.Dir(exe)) {
		return exe, admin.UpdateModeSelf
	}
	return exe, ""
}

func (a *app) reexec(runner *gateway.Runner, exe string) error {
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = runner.Shutdown(shutCtx)
	_ = a.store.Close()
	fmt.Fprintf(a.err, "Restarting %s\n", exe)
	return syscall.Exec(exe, []string{exe, "server", "start"}, os.Environ())
}

func (a *app) printSetupHint(token string) {
	if f, ok := a.err.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprintf(a.err, "\nSet the admin password here:\n%s\n\n", admin.SetupURL(a.cfg.AdminListen, token))
		return
	}
	fmt.Fprintf(a.err, "Admin password is not set. The setup link token is in %s\n", filepath.Join(a.cfg.DataDir, config.SetupTokenFile))
}

func (a *app) adminCmd(args []string) error {
	if len(args) != 1 || args[0] != "reset-password" {
		return fmt.Errorf("usage: codex-gateway admin reset-password")
	}
	token, err := admin.ResetPassword(context.Background(), a.store, a.cfg.DataDir)
	if err != nil {
		return err
	}
	listen := a.cfg.AdminListen
	if listen == "" {
		listen = config.DefaultAdminListen
	}
	link := admin.SetupURL(listen, token)
	if a.jsonOut {
		return a.printJSON(map[string]string{"setup_url": link})
	}
	fmt.Fprintf(a.out, "Admin password cleared. Every open admin session is signed out.\n\nOpen this link to set a new one:\n%s\n", link)
	if a.cfg.AdminListen == "" {
		fmt.Fprintf(a.out, "\nThe admin page is off. Unset %s=off and restart the service first.\n", config.EnvAdminListen)
	}
	return nil
}
