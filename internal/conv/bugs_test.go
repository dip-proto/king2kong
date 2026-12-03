package conv

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRejectsEmptyGoFile(t *testing.T) {
	dir := probeModule(t, "classic", map[string]string{"main.go": "package main\nfunc main() {}\n", "broken.go": ""})
	if _, err := Load(dir, "./..."); err == nil {
		t.Fatal("expected an error for an empty Go file")
	}
}

func TestBugRegressions(t *testing.T) {
	t.Run("FloatVar and UintsVar", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

func main() {
	app := kingpin.New("probe", "")
	var ratio float64
	var ids []uint
	app.Flag("ratio", "").FloatVar(&ratio)
	app.Flag("id", "").UintsVar(&ids)
	kingpin.MustParse(app.Parse(os.Args[1:]))
	fmt.Println(ratio, ids)
}
`,
		})
		assertConverted(t, res)
	})

	t.Run("Time value method on kingpin v3", func(t *testing.T) {
		res := convertProbeFrom(t, "treeapp", map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"
	"time"

	"github.com/fastly/kingpin"
)

func main() {
	app := kingpin.New("probe", "")
	since := app.Flag("since", "").Time(time.RFC3339)
	kingpin.MustParse(app.Parse(os.Args[1:]))
	fmt.Println(since)
}
`,
		})
		assertConverted(t, res)
	})

	t.Run("package var prior default preserved", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

var host = "localhost"

func main() {
	app := kingpin.New("probe", "")
	app.Flag("host", "").StringVar(&host)
	kingpin.MustParse(app.Parse(os.Args[1:]))
	fmt.Println(host)
}
`,
		})
		assertConverted(t, res)
		found := false
		for _, src := range res.NewFiles {
			found = found || strings.Contains(src, `default:"localhost"`)
		}
		if !found {
			t.Fatal(`expected default:"localhost" in the generated CLI`)
		}
	})

	t.Run("map literal help and map cell flags", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

var slotHelp = map[string]string{
	"recv":  "on request",
	"fetch": "on fetch",
}

var slots = []string{"recv", "fetch"}

type specFlags struct {
	slotFiles map[string]*string
}

func (s *specFlags) register(cmd *kingpin.CmdClause) {
	s.slotFiles = map[string]*string{}
	for _, slot := range slots {
		v := new(string)
		s.slotFiles[slot] = v
		cmd.Flag(slot, fmt.Sprintf("File for %s (%s)", slot, slotHelp[slot])).StringVar(v)
	}
}

type checkCmd struct {
	spec specFlags
}

func (c *checkCmd) run(*kingpin.ParseContext) error {
	for k, v := range c.spec.slotFiles {
		fmt.Println(k, *v)
	}
	return nil
}

func main() {
	app := kingpin.New("probe", "")
	c := &checkCmd{}
	cmd := app.Command("check", "").Action(c.run)
	c.spec.register(cmd)
	kingpin.MustParse(app.Parse(os.Args[1:]))
}
`,
		})
		assertConverted(t, res)
		mainSrc := convertedFile(res, "main.go")
		if !strings.Contains(mainSrc, `help:"File for recv (on request)"`) {
			t.Fatalf("expected folded map help in main.go, got:\n%s", mainSrc)
		}
		if !strings.Contains(mainSrc, `slotFiles["recv"]`) {
			t.Fatalf("expected AfterApply populating slotFiles, got:\n%s", mainSrc)
		}
	})

	t.Run("command flag to same-package global var", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

var verbose bool

type serveCmd struct{ port int }

func (s *serveCmd) run(*kingpin.ParseContext) error {
	fmt.Println(s.port, verbose)
	return nil
}

func main() {
	app := kingpin.New("probe", "")
	s := &serveCmd{}
	cmd := app.Command("serve", "").Action(s.run)
	cmd.Flag("port", "").IntVar(&s.port)
	cmd.Flag("verbose", "").BoolVar(&verbose)
	kingpin.MustParse(app.Parse(os.Args[1:]))
}
`,
		})
		assertConverted(t, res)
		if src := convertedFile(res, "main.go"); strings.Contains(src, "main.verbose") {
			t.Fatalf("generated invalid package-qualified main.verbose:\n%s", src)
		}
	})

	t.Run("named return assignment with bare return not deleted", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

func setup(app *kingpin.Application) (count int) {
	app.Flag("verbose", "").Bool()
	count = 42
	return
}

func main() {
	app := kingpin.New("probe", "")
	n := setup(app)
	kingpin.MustParse(app.Parse(os.Args[1:]))
	fmt.Println(n)
}
`,
		})
		mainSrc := convertedFile(res, "main.go")
		if !strings.Contains(mainSrc, "count = 42") {
			t.Fatalf("assignment to named return var was deleted:\n%s", mainSrc)
		}
		assertValidGo(t, res)
	})

	t.Run("range assign to outer var is not deleted", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

func main() {
	app := kingpin.New("probe", "")
	last := "before"
	for _, last = range []string{"first", "second"} {
		app.Flag(last, "").Bool()
	}
	kingpin.MustParse(app.Parse(os.Args[1:]))
	fmt.Println(last)
}
`,
		})
		mainSrc := convertedFile(res, "main.go")
		if !strings.Contains(mainSrc, "for _, last = range") {
			t.Fatalf("range loop assigning to outer var was deleted:\n%s", mainSrc)
		}
		assertValidGo(t, res)
	})

	t.Run("map cell cleanup preserves unbound map entries", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

type runCmd struct {
	slots map[string]*string
}

func (r *runCmd) register(cmd *kingpin.CmdClause) {
	r.slots = map[string]*string{}
	bound := new(string)
	r.slots["bound"] = bound
	cmd.Flag("bound", "").StringVar(bound)
	unbound := new(string)
	r.slots["unbound"] = unbound
}

func (r *runCmd) run(*kingpin.ParseContext) error {
	fmt.Println(len(r.slots))
	return nil
}

func main() {
	app := kingpin.New("probe", "")
	r := &runCmd{}
	cmd := app.Command("run", "").Action(r.run)
	r.register(cmd)
	kingpin.MustParse(app.Parse(os.Args[1:]))
}
`,
		})
		mainSrc := convertedFile(res, "main.go")
		if !strings.Contains(mainSrc, `r.slots["unbound"]`) {
			t.Fatalf("unbound map entry was deleted:\n%s", mainSrc)
		}
		if !strings.Contains(mainSrc, `r.slots = map[string]*string{}`) {
			t.Fatalf("map initialization was deleted even though unbound entry stayed:\n%s", mainSrc)
		}
		assertValidGo(t, res)
	})

	t.Run("standalone test flags do not hoist later locals, non-zero vars, or conditional flags", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"os"

	"github.com/alecthomas/kingpin/v2"
)

func main() {
	app := kingpin.New("probe", "")
	app.Flag("ok", "").Bool()
	kingpin.MustParse(app.Parse(os.Args[1:]))
}
`,
			"main_test.go": `package main

import (
	"testing"

	"github.com/alecthomas/kingpin/v2"
)

func TestLaterLocalAction(t *testing.T) {
	app := kingpin.New("test", "")
	var dst string
	act := func(*kingpin.ParseContext) error { return nil }
	app.Flag("flag", "").Action(act).StringVar(&dst)
	_, _ = app.Parse(nil)
}

func TestInitializedVar(t *testing.T) {
	app := kingpin.New("test", "")
	value := "initial"
	app.Flag("flag", "").StringVar(&value)
	_, _ = app.Parse(nil)
}

func TestConditionalFlag(t *testing.T) {
	app := kingpin.New("test", "")
	if false {
		app.Flag("cond", "").Bool()
	}
	_, _ = app.Parse(nil)
}
`,
		})
		testSrc := convertedFile(res, "main_test.go")
		if strings.Contains(testSrc, "FlagAction") {
			t.Fatalf("hoisted action referencing local declared after kingpin.New:\n%s", testSrc)
		}
		if strings.Contains(testSrc, "Cond bool") {
			t.Fatalf("hoisted conditional flag inside if false:\n%s", testSrc)
		}
		if !strings.Contains(testSrc, `app.Flag("flag", "").StringVar(&value)`) {
			t.Fatalf("dropped StringVar(&value) leaving value := \"initial\" unused:\n%s", testSrc)
		}
	})

	t.Run("non-struct SetValue literal and named return bound to flag do not panic", func(t *testing.T) {
		res := convertProbe(t, map[string]string{
			"main.go": `package main

import (
	"fmt"
	"os"

	"github.com/alecthomas/kingpin/v2"
)

type items []string

func (s *items) Set(v string) error { *s = append(*s, v); return nil }
func (s *items) String() string     { return "" }

func run() (port int) {
	app := kingpin.New("probe", "")
	s := items{"a"}
	app.Flag("item", "").SetValue(&s)
	app.Flag("port", "").IntVar(&port)
	kingpin.MustParse(app.Parse(os.Args[1:]))
	fmt.Println(s)
	return port
}

func main() { fmt.Println(run()) }
`,
		})
		assertValidGo(t, res)
	})
}

func TestExportedAndImportNameSanitizing(t *testing.T) {
	prog := &Program{}
	for name, want := range map[string]string{"_port": "Port", "__": "Field"} {
		if got := prog.exported(name); got != want {
			t.Errorf("exported(%q) = %q, want %q", name, got, want)
		}
	}

	imports := map[string]string{}
	for _, imp := range [][2]string{{"os", "os"}, {"github.com/my-org/config", "config"}} {
		if got := importNameAvoiding(imports, imp[0], imp[1], map[string]bool{imp[1]: true}); !token.IsIdentifier(got) {
			t.Errorf("importNameAvoiding(%q) returned the invalid identifier %q", imp[0], got)
		}
	}
}

func assertConverted(t *testing.T, res *Result) {
	t.Helper()
	if len(res.Issues) > 0 {
		t.Fatalf("unexpected issues: %+v", res.Issues)
	}
	assertValidGo(t, res)
}

func assertValidGo(t *testing.T, res *Result) {
	t.Helper()
	fset := token.NewFileSet()
	for _, files := range []map[string]string{res.Files, res.NewFiles} {
		for path, src := range files {
			if !strings.HasSuffix(path, ".go") {
				continue
			}
			if _, err := parser.ParseFile(fset, path, src, 0); err != nil {
				t.Fatalf("invalid Go in %s: %v\n%s", path, err, src)
			}
		}
	}
}

func convertedFile(res *Result, name string) string {
	for path, src := range res.Files {
		if filepath.Base(path) == name {
			return src
		}
	}
	return ""
}
