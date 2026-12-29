// ApiStorm tests HTTP APIs and SMPP connections.
package main

import (
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata" // schedules need time zones, and small containers have none

	"apistorm/internal/cli"
	"apistorm/internal/engine"
	"apistorm/internal/server"
)

//go:embed web
var web embed.FS

const usage = `ApiStorm %s

  apistorm [serve] [options]        start the server and its page
  apistorm migrate --from DIR       copy the data of the Node version into an empty data folder
  apistorm passwd NAME              set a new password (read from the terminal or a pipe); stop the server first
  apistorm health                   exit code 0 when the server of this computer answers (for containers)
  apistorm version

Options:
  --port 7070        port of the page          (APISTORM_PORT)
  --host 127.0.0.1   address to listen on      (APISTORM_HOST)
  --cb-port 7071     port for callbacks        (APISTORM_CB_PORT)
  --cb-host 127.0.0.1  address for callbacks   (APISTORM_CB_HOST); 0.0.0.0 lets other computers reach it
  --data-dir DIR     where the data is kept    (APISTORM_DATA), default ~/.apistorm/<instance>
  --instance NAME    name shown in the page; every instance has its own data (APISTORM_INSTANCE)
  --color COLOR      colour of the name, e.g. "crimson" for production (APISTORM_COLOR)
  --user, --password create or update an administrator (APISTORM_USER, APISTORM_PASSWORD)

More environment variables:
  APISTORM_SECRET_KEY   encrypts the stored data; without it a key file is kept in the data folder
  APISTORM_PUBLIC_URL   address of the page behind a reverse proxy
  APISTORM_SCRIPTS=off  switches off request scripts
  APISTORM_METRICS_TOKEN_FILE  file with a token that only opens /metrics, for Prometheus; created when missing
` + cli.Help

func main() {
	if a := os.Args[1:]; len(a) > 0 && slices.Contains(cli.Commands, a[0]) {
		engine.ScriptsEnabled = os.Getenv("APISTORM_SCRIPTS") != "off"
		stop := make(chan os.Signal, 3)
		signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
		dir := func(instance string) (string, error) {
			if instance == "" {
				if d := os.Getenv("APISTORM_DATA"); d != "" {
					return d, nil
				}
				instance = os.Getenv("APISTORM_INSTANCE")
			}
			return dataDir(instance)
		}
		os.Exit(cli.Run(a[0], a[1:], server.Config{Secret: os.Getenv("APISTORM_SECRET_KEY")}, dir, stop, os.Stdout, os.Stderr))
	}
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "apistorm: "+err.Error())
		os.Exit(2)
	}
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

var goodInstance = regexp.MustCompile(`^[\w-]{1,40}$`)

// dataDir is the default data folder of an instance.
func dataDir(instance string) (string, error) {
	if instance == "" {
		instance = "default"
	}
	if !goodInstance.MatchString(instance) {
		return "", fmt.Errorf("the instance name may only contain letters, digits, - and _")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("say where to keep the data with --data-dir: %w", err)
	}
	return filepath.Join(home, ".apistorm", instance), nil
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	f := flag.NewFlagSet("apistorm", flag.ContinueOnError)
	f.Usage = func() { fmt.Fprintf(os.Stderr, usage, engine.Version) }
	var c server.Config
	port := f.String("port", env("APISTORM_PORT", "7070"), "")
	cbPort := f.String("cb-port", env("APISTORM_CB_PORT", "7071"), "")
	f.StringVar(&c.Host, "host", env("APISTORM_HOST", "127.0.0.1"), "")
	f.StringVar(&c.CBHost, "cb-host", env("APISTORM_CB_HOST", "127.0.0.1"), "")
	f.StringVar(&c.DataDir, "data-dir", env("APISTORM_DATA", ""), "")
	f.StringVar(&c.DataDir, "data", c.DataDir, "")
	f.StringVar(&c.Instance, "instance", env("APISTORM_INSTANCE", ""), "")
	f.StringVar(&c.Color, "color", env("APISTORM_COLOR", ""), "")
	f.StringVar(&c.User, "user", env("APISTORM_USER", ""), "")
	f.StringVar(&c.Password, "password", env("APISTORM_PASSWORD", ""), "")
	from := f.String("from", "", "")
	if err := f.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return fmt.Errorf("see apistorm --help")
	}
	c.Secret, c.PublicURL, c.MetricsToken = os.Getenv("APISTORM_SECRET_KEY"), os.Getenv("APISTORM_PUBLIC_URL"), os.Getenv("APISTORM_METRICS_TOKEN_FILE")
	engine.ScriptsEnabled = os.Getenv("APISTORM_SCRIPTS") != "off"
	if c.Instance != "" && !goodInstance.MatchString(c.Instance) {
		return fmt.Errorf("the instance name may only contain letters, digits, - and _")
	}
	if c.DataDir == "" {
		d, err := dataDir(c.Instance)
		if err != nil {
			return err
		}
		c.DataDir = d
	}
	var err error
	if c.DataDir, err = filepath.Abs(c.DataDir); err != nil {
		return err
	}
	for _, p := range []struct {
		text string
		to   *int
	}{{*port, &c.Port}, {*cbPort, &c.CBPort}} {
		if *p.to, err = strconv.Atoi(p.text); err != nil || *p.to < 0 || *p.to > 65535 {
			return fmt.Errorf("%q is not a port", p.text)
		}
	}
	switch cmd {
	case "serve":
		return serve(c)
	case "version":
		fmt.Println(engine.Version)
		return nil
	case "help":
		f.Usage()
		return nil
	case "migrate":
		return migrate(c, *from)
	case "passwd":
		return passwd(c, f.Arg(0))
	case "health":
		return health(c)
	}
	return fmt.Errorf("unknown command %s, see apistorm --help", cmd)
}

func serve(c server.Config) error {
	c.Web, _ = fs.Sub(web, "web")
	c.Log = func(m string) { fmt.Println("  " + m) }
	s, err := server.Start(c)
	if err != nil {
		return err
	}
	login := "no login needed on this computer"
	if s.NeedsLogin() {
		login = "login required"
	}
	fmt.Printf("\n  ApiStorm %s %s\n  Page ... %s (%s)\n  Data ... %s\n\n", engine.Version, c.Instance, s.URL(), login, c.DataDir)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	s.Close()
	return nil
}

func health(c server.Config) error {
	host := c.Host
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	hc := http.Client{Timeout: 4 * time.Second}
	res, err := hc.Get("http://" + net.JoinHostPort(host, strconv.Itoa(c.Port)) + "/api/health")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("the server answered %s", res.Status)
	}
	return nil
}

func migrate(c server.Config, from string) error {
	if from == "" {
		return fmt.Errorf("say where the old data is: apistorm migrate --from DIR")
	}
	if _, err := os.Stat(filepath.Join(from, "collections.json")); err != nil {
		return fmt.Errorf("%s contains no collections.json", from)
	}
	msg, err := server.MigrateInto(c, from)
	if err == nil {
		fmt.Println(msg)
	}
	return err
}

func passwd(c server.Config, name string) error {
	if name == "" {
		return fmt.Errorf("say whose password: apistorm passwd NAME")
	}
	fmt.Fprint(os.Stderr, "New password: ")
	var p string
	if _, err := fmt.Scanln(&p); err != nil {
		return fmt.Errorf("no password was entered")
	}
	if err := server.SetPassword(c, name, p); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "The password was changed.")
	return nil
}
