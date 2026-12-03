package kongcompat

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"
)

func TestHelpAndVersionWhenExitReturns(t *testing.T) {
	type listCmd struct {
		All bool `short:"a"`
	}
	type cli struct {
		Debug   bool             `short:"d"`
		Version kong.VersionFlag `short:"V"`
		List    listCmd          `cmd:"" help:"List items."`
	}
	for _, tc := range []struct {
		args                []string
		wantErr             string
		version, debug, all bool
	}{
		{args: []string{"list", "--help"}},
		{args: []string{"-dh", "list"}, debug: true},
		{args: []string{"list", "--help", "--help"}, wantErr: "cannot be repeated"},
		{args: []string{"--version", "list", "-a"}, version: true, all: true},
		{args: []string{"-dV", "list"}, version: true, debug: true},
		{args: []string{"--version", "--bogus"}, wantErr: "unknown long flag '--bogus'"},
	} {
		var c cli
		var out bytes.Buffer
		exits := 0
		app := New(&c, "tool", "A tool.", HelpShortFlag('h')).Version("1.2.3").Writers(&out, &out).Terminate(func(int) { exits++ })
		cmd, err := app.Parse(tc.args)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q: got %v, want an error containing %q", tc.args, err, tc.wantErr)
			}
			continue
		}
		outOK := strings.Count(out.String(), "usage:") == 1
		if tc.version {
			outOK = out.String() == "1.2.3\n"
		}
		if err != nil || cmd != "list" || exits != 1 || !outOK || c.Debug != tc.debug || c.List.All != tc.all {
			t.Errorf("%q: got (%q, %v), %d exits, debug=%v, all=%v, output:\n%s", tc.args, cmd, err, exits, c.Debug, c.List.All, out.String())
		}
	}
}

func TestUsageIgnoresDefaultCommand(t *testing.T) {
	type runCmd struct {
		Port int `help:"Port to listen on."`
	}
	type cli struct {
		Run runCmd `cmd:"" default:"1" help:"Run the server."`
	}
	var c cli
	var out bytes.Buffer
	app := New(&c, "tool", "Root help.").Writers(&out, &out).Terminate(nil)
	app.Usage(nil)
	got := out.String()
	if !strings.Contains(got, "Root help.") || !strings.Contains(got, "usage: tool [<flags>] <command>") || strings.Contains(got, "usage: tool run") {
		t.Fatalf("Usage(nil) descended into the default command:\n%s", got)
	}
}

func TestCheckSeparatorsAndScalars(t *testing.T) {
	type cli struct {
		Ints      []int             `sep:","`
		PlainInts []int             `sep:"none"`
		Tags      []string          `enum:"a,b,c" sep:","`
		Pairs     map[string]string `mapsep:","`
		Timeout   time.Duration
		Flag      bool `arg:"" optional:"" type:"boolarg"`
	}
	var c cli
	k := kong.Must(&c, Values())
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"--ints", "1,2,3"}, true},
		{[]string{"--ints", "1,bad"}, false},
		{[]string{"--ints="}, true},
		{[]string{"--plain-ints="}, false},
		{[]string{"--tags", "a,b"}, true},
		{[]string{"--tags", "a,z"}, false},
		{[]string{"--pairs", "a=1,bad"}, false},
		{[]string{"notabool"}, false},
		{[]string{"--timeout", "notaduration"}, false},
	} {
		if err := Check(k, tc.args); (err == nil) != tc.ok {
			t.Errorf("Check(%q) = %v, want ok=%v", tc.args, err, tc.ok)
		}
	}
}

func TestPositionalMapDefaultSplitting(t *testing.T) {
	type cli struct {
		Pairs map[string]string `arg:"" optional:"" default:"a=1\nb=2" mapsep:"\n"`
	}
	var c cli
	app := New(&c, "tool", "").Terminate(nil)
	if _, err := app.Parse(nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Pairs["a"] != "1" || c.Pairs["b"] != "2" || len(c.Pairs) != 2 {
		t.Fatalf("got %#v, want map[a:1 b:2]", c.Pairs)
	}
}

func TestCheckDefaultValidatesEnumEnv(t *testing.T) {
	type cli struct {
		Loc string `env:"TEST_KONGCOMPAT_LOC" default:"US" enum:"US,EU"`
	}
	t.Setenv("TEST_KONGCOMPAT_LOC", "MARS")
	var c cli
	k := kong.Must(&c, Values())
	err := Check(k, nil)
	if err == nil || !strings.Contains(err.Error(), "enum value must be one of US,EU, got 'MARS'") {
		t.Fatalf("got %v, want kingpin enum error", err)
	}
}

func TestSyncPreservesInterpolatedHelp(t *testing.T) {
	type cli struct{}
	var c cli
	app := New(&c, "tool", "Version ${ver}", kong.Vars{"ver": "2.0"})
	if got := app.Model().Help; got != "Version 2.0" {
		t.Fatalf("got %q, want %q", got, "Version 2.0")
	}
}

type dualHintCmd struct {
	Target string
}

func (*dualHintCmd) Hints() map[string][]string {
	return map[string][]string{"target": {"alpha"}}
}

func (*dualHintCmd) HintActions() map[string]func() []string {
	return map[string]func() []string{"target": func() []string { return []string{"beta"} }}
}

func TestHintsOfMergesHintsAndHintActions(t *testing.T) {
	type cli struct {
		Run dualHintCmd `cmd:""`
	}
	var c cli
	k := kong.Must(&c, Values())
	got := Complete(k, []string{"run", "--target", ""})
	hasAlpha, hasBeta := false, false
	for _, item := range got {
		if item == "alpha" {
			hasAlpha = true
		}
		if item == "beta" {
			hasBeta = true
		}
	}
	if !hasAlpha || !hasBeta {
		t.Fatalf("expected both alpha and beta, got %v", got)
	}
}

func TestFlagAndArgActions(t *testing.T) {
	var seen []string
	action := func(el *ParseElement, _ *ParseContext) error {
		name := ""
		if el.OneOf.Flag != nil {
			name = "--" + el.OneOf.Flag.Model().Name
		} else {
			name = el.OneOf.Arg.Model().Name
		}
		seen = append(seen, name+"="+*el.Value)
		if *el.Value == "" {
			return errors.New(name + " must not be empty")
		}
		return nil
	}

	var c struct {
		Name string
		Item string `arg:"" optional:""`
	}
	app := New(&c, "tool", "", FlagAction("name", action), ArgAction("item", action))
	if _, err := app.Parse([]string{"--name", ""}); err == nil || err.Error() != "--name must not be empty" {
		t.Fatalf("got %v, want empty flag error", err)
	}
	if _, err := app.Parse([]string{"--name", "ok", ""}); err == nil || err.Error() != "item must not be empty" {
		t.Fatalf("got %v, want empty arg error", err)
	}
	seen = nil
	if _, err := app.Parse([]string{"--name", "ok", "thing"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Join(seen, ",") != "--name=ok,item=thing" {
		t.Fatalf("got %v", seen)
	}
}

func TestFatalIfErrorPercentInPrefix(t *testing.T) {
	var c struct{}
	var out bytes.Buffer
	app := New(&c, "tool", "").Writers(&out, &out).Terminate(nil)
	app.FatalIfError(errors.New("boom"), "url %s", "https://example.com/a%20b")
	want := "tool: error: url https://example.com/a%20b: boom\n"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

type guardedRunCmd struct {
	ran *bool
}

func (r *guardedRunCmd) AfterApply() error {
	*r.ran = true
	return nil
}

func TestFlagActionRejectsBeforeCommandAfterApply(t *testing.T) {
	ran := false
	var c struct {
		Guard string
		Run   guardedRunCmd `cmd:""`
	}
	c.Run.ran = &ran
	guardErr := errors.New("guard rejected")
	app := New(&c, "tool", "", FlagAction("guard", func(*ParseElement, *ParseContext) error {
		return guardErr
	}))
	if _, err := app.Parse([]string{"--guard=x", "run"}); !errors.Is(err, guardErr) {
		t.Fatalf("got err %v, want %v", err, guardErr)
	}
	if ran {
		t.Fatal("the command's AfterApply ran before the flag action rejected the input")
	}
}

func TestMapValuesKeepCommasWithoutSeparator(t *testing.T) {
	var none struct {
		Pairs map[string]string `mapsep:"none"`
	}
	var newline struct {
		Pairs map[string]string `mapsep:"\n"`
	}
	for _, tc := range []struct {
		cli   any
		pairs *map[string]string
	}{{&none, &none.Pairs}, {&newline, &newline.Pairs}} {
		if _, err := New(tc.cli, "tool", "").Parse([]string{"--pairs", "a=b,c"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := *tc.pairs; got["a"] != "b,c" || len(got) != 1 {
			t.Errorf("got %#v, want map[a:b,c]", got)
		}
	}
}

func TestPositionalArgsAreNotSplit(t *testing.T) {
	var c struct {
		Nums []int `arg:"" optional:"" sep:","`
	}
	app := New(&c, "tool", "")
	if err := Check(app.Kong, []string{"1,2"}); err == nil {
		t.Fatal("Check accepted the unsplit positional token 1,2")
	}
	if _, err := app.Parse([]string{"1,2"}); err == nil {
		t.Fatal("Parse accepted the unsplit positional token 1,2")
	}
	if err := Check(app.Kong, []string{"1", "2"}); err != nil {
		t.Fatalf("Check rejected separate tokens: %v", err)
	}
	if _, err := app.Parse([]string{"1", "2"}); err != nil || !reflect.DeepEqual(c.Nums, []int{1, 2}) {
		t.Fatalf("got %v, %v, want [1 2]", c.Nums, err)
	}

	var withDefault struct {
		Nums []int `arg:"" optional:"" default:"1,2" sep:","`
	}
	if _, err := New(&withDefault, "tool", "").Parse(nil); err != nil || !reflect.DeepEqual(withDefault.Nums, []int{1, 2}) {
		t.Fatalf("default: got %v, %v, want [1 2]", withDefault.Nums, err)
	}

	var strs struct {
		Items []string `arg:"" optional:""`
	}
	if _, err := New(&strs, "tool", "").Parse([]string{"a,b"}); err != nil || !reflect.DeepEqual(strs.Items, []string{"a,b"}) {
		t.Fatalf("got %q, %v, want [a,b]", strs.Items, err)
	}
}

var errGuardFlag = errors.New("guard flag rejected")

type guardFlags struct {
	Guard string
}

func (*guardFlags) FlagActions() map[string][]Action {
	return map[string][]Action{"guard": {func(*ParseElement, *ParseContext) error { return errGuardFlag }}}
}

// TestCommandFlagActions checks the actions a command struct gives through FlagActions, including structs embedded via embed:"" or kong:"embed".
// With Values they run as kong applies the flag, without it once kong is done.
func TestCommandFlagActions(t *testing.T) {
	type cli struct {
		Flags guardFlags    `embed:""`
		Run   guardedRunCmd `cmd:""`
	}
	ran := false
	var c cli
	c.Run.ran = &ran
	if _, err := New(&c, "tool", "").Parse([]string{"--guard=x", "run"}); !errors.Is(err, errGuardFlag) || ran {
		t.Fatalf("with Values: got err %v, AfterApply ran: %v", err, ran)
	}
	var plain cli
	plain.Run.ran = new(bool)
	k := kong.Must(&plain, kong.Exit(func(int) {}))
	if _, err := Parse(k, []string{"--guard=x", "run"}, nil); !errors.Is(err, errGuardFlag) {
		t.Fatalf("without Values: got err %v", err)
	}

	type kongTagCLI struct {
		Flags guardFlags    `kong:"embed"`
		Run   guardedRunCmd `cmd:""`
	}
	ran = false
	var kc kongTagCLI
	kc.Run.ran = &ran
	if _, err := New(&kc, "tool", "").Parse([]string{"--guard=x", "run"}); !errors.Is(err, errGuardFlag) || ran {
		t.Fatalf("kong:\"embed\": got err %v, AfterApply ran: %v", err, ran)
	}
}

func TestStripFlagsPreservesInvalidUTF8(t *testing.T) {
	var c struct {
		File string `short:"f"`
	}
	app := New(&c, "tool", "", HelpShortFlag('h')).Terminate(nil)
	raw := "a\xffb"
	args := []string{"-hf" + raw}
	scanned, err := scan(app.Kong, args, true)
	if err != nil {
		t.Fatalf("unexpected scan error: %v", err)
	}
	got := stripFlags(app.Kong, scanned, args, true, false)
	want := []string{"-f" + raw}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

type selfEmbeddingCLI struct {
	Name string
	Next *selfEmbeddingCLI `kong:"-" embed:""`
}

// TestSelfEmbeddingIgnoredField checks that looking for actions stops on a struct that embeds itself through a field kong ignores.
func TestSelfEmbeddingIgnoredField(t *testing.T) {
	var c selfEmbeddingCLI
	if _, err := New(&c, "tool", "").Parse([]string{"--name", "x"}); err != nil || c.Name != "x" {
		t.Fatalf("got %v, name %q", err, c.Name)
	}
}
