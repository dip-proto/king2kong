package kongcompat

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/alecthomas/kong"
)

// Parse parses args the way kingpin's Application.Parse did and returns the
// full name of the selected command, such as "db migrate".
//
// It also handles what kingpin applications got for free.
// --help and the help command print usage with uc, or with kingpin's default
// template when uc is nil.
// --completion-bash, --completion-script-bash and --completion-script-zsh
// answer the shell.
// Errors use kingpin's wording.
// Usage goes to the parser's Stdout, and the parser's Exit is called
// wherever kingpin would have exited.
func Parse(k *kong.Kong, args []string, uc *UsageContext) (string, error) {
	return parseWithApp(nil, k, args, uc)
}

func parseWithApp(a *Application, k *kong.Kong, args []string, uc *UsageContext) (string, error) {
	if version == 2 {
		expanded, err := ExpandArgs(args)
		if err != nil {
			return "", err
		}
		args = expanded
	}
	// After "--" everything is an argument, completion flags included.
	flags := args
	for i, a := range args {
		if a == "--" {
			flags = args[:i]
			break
		}
	}
	for _, a := range flags {
		switch a {
		case "--help-long", "--help-man":
			if version != 2 {
				continue
			}
			tmpl := pick(v2LegacyLongHelpTemplate, v2LongHelpTemplate, v2LongHelpTemplate)
			if a == "--help-man" {
				tmpl = pick(v2LegacyManPageTemplate, v2ManPageTemplate, v2ManPageTemplate)
			}
			// A syntax error still comes first, values are not checked.
			s, err := scan(k, without(args, a), true)
			if err != nil {
				return "", err
			}
			if err := usageAt(alwaysStdout(k), k, s.path, &UsageContext{Template: tmpl}); err != nil {
				return "", err
			}
			k.Exit(0)
			return "", nil
		case "--completion-script-bash", "--completion-script-zsh":
			shell := strings.TrimPrefix(a, "--completion-script-")
			if err := CompletionScript(alwaysStdout(k), k.Model.Name, shell); err != nil {
				return "", err
			}
			k.Exit(0)
			return "", nil
		}
	}
	for i, a := range flags {
		if a == "--completion-bash" {
			rest := append(append([]string{}, args[:i]...), args[i+1:]...)
			fmt.Fprint(alwaysStdout(k), strings.Join(Complete(k, rest), "\n"))
			k.Exit(0)
			return "", nil
		}
	}

	// kingpin printed the version before checking any value or handling --help, as long as the command line up to the flag made sense.
	// If Exit returns, as with Terminate(nil), kingpin went on parsing the rest, so the flag is only stripped right before kong parses, to keep kong from printing and exiting again.
	sawVersion := false
	if i, vf := versionFlagAt(k, flags); i >= 0 {
		if s, err := scan(k, args[:i+1], true); err == nil && s.given[vf.Value] {
			fmt.Fprintln(k.Stdout, kongVar(k, "version"))
			k.Exit(0)
			sawVersion = true
		}
	}

	// Values must be decoded only once, by kong's Parse, since a value's Set
	// may do more than store it.
	// Until then, just follow the command line the way kingpin read it.
	scanned, err := scan(k, args, true)
	if err != nil {
		// kingpin checked the defaults even before the syntax.
		if _, ferr := scan(k, args, false); ferr != nil {
			return "", ferr
		}
		return "", err
	}
	path := scanned.path
	if scanned.sawHelp {
		if err := usageAt(k.Stdout, k, path, uc); err != nil {
			return "", err
		}
		// kingpin v3 exited with status 1 after --help, v2 with 0.
		k.Exit(pickStatus(0, 1))
	}
	if len(path) > 1 && isHelpCommand(path[1]) {
		sel := path[1]
		// kingpin still decoded the values before running help, so a bad
		// one is an error.
		s := newChecker(args, false)
		s.noRequired = true
		s.enter(k.Model.Node)
		if err := s.run(); err != nil {
			return "", err
		}
		// help [<command>...] shows the usage of the named command.
		target := scanned.helpArgs
		// kingpin's help command ignored default commands.
		// With no command named, it showed the application's usage, and it
		// failed on an unknown command.
		// When the program turned exiting off, as the Fastly CLI does,
		// kingpin went on to show the usage of what it recognized.
		var targetPath []*kong.Node
		if len(target) > 0 {
			s, err := scanHelp(k, target)
			if err != nil {
				fmt.Fprintf(k.Stderr, "%s: error: %s\n", k.Model.Name, err)
				k.Exit(1)
			}
			targetPath = s.path
		}
		if err := usageAt(k.Stdout, k, targetPath, uc); err != nil {
			return "", err
		}
		k.Exit(0)
		return sel.Name, nil
	}
	if err := Check(k, args); err != nil {
		if errors.Is(err, ErrCommandNotSpecified) {
			// kingpin printed only the usage when no command was given.
			if uerr := usageAt(k.Stdout, k, path, uc); uerr != nil {
				return "", uerr
			}
			k.Exit(pickStatus(0, 1))
		}
		return "", err
	}
	kongArgs := args
	if scanned.sawHelp || sawVersion {
		kongArgs = stripFlags(k, scanned, args, scanned.sawHelp, sawVersion)
	}
	pending := prepareElementActions(a, k, scanned)
	if pending != nil {
		pendingActions.Store(k, pending)
		defer pendingActions.Delete(k)
	}
	// keepUnselected goes first and clears the variables of unselected
	// values, so readLikeKingpin never looks them up.
	kctx, err := func() (*kong.Context, error) {
		keep := keepUnselected(k, path)
		defer keep()
		restore := readLikeKingpin(k, scanned.given)
		defer restore()
		return k.Parse(dashAsEmpty(kongArgs))
	}()
	if err != nil {
		if pending != nil && pending.actionErr != nil {
			return "", pending.actionErr
		}
		return "", valueError(k, err)
	}
	if pending != nil {
		if err := pending.runRemaining(); err != nil {
			return "", err
		}
	}
	return FullCommand(kctx), nil
}

// keepUnselected stops kong from changing the values of commands that args
// do not select.
// kong resets every value in the grammar from its default or environment
// variable, while kingpin left those values alone.
// Until restore is called, they have no default and no variable, and
// restore puts back what they held.
// A value that shares its Go variable with a selected command is left to
// kong.
func keepUnselected(k *kong.Kong, path []*kong.Node) (restore func()) {
	selected := map[*kong.Node]bool{}
	for _, n := range path {
		selected[n] = true
	}
	parsed := map[uintptr]bool{}
	var others []*kong.Value
	nodes(k.Model.Node, func(n *kong.Node) {
		for _, v := range ownValues(n) {
			switch {
			case !v.Target.CanAddr():
			case selected[n]:
				parsed[v.Target.Addr().Pointer()] = true
			default:
				others = append(others, v)
			}
		}
	})
	type saved struct {
		v          *kong.Value
		target     reflect.Value
		hasDefault bool
		def        string
		envs       []string
	}
	var keep []saved
	for _, v := range others {
		if parsed[v.Target.Addr().Pointer()] {
			continue
		}
		// kong works on a spare value instead, so the real one stays as it
		// is all along, hooks included.
		keep = append(keep, saved{v, v.Target, v.HasDefault, v.Default, v.Tag.Envs})
		v.Target = reflect.New(v.Target.Type()).Elem()
		v.HasDefault, v.Default, v.Tag.Envs = false, "", nil
	}
	return func() {
		for _, s := range keep {
			s.v.Target = s.target
			s.v.HasDefault, s.v.Default, s.v.Tag.Envs = s.hasDefault, s.def, s.envs
		}
	}
}

// dashAsEmpty replaces each lone "-" before "--" with an empty value, as
// kingpin read it.
func dashAsEmpty(args []string) []string {
	out := args
	for i, a := range args {
		if a == "--" {
			break
		}
		if a == "-" {
			if &out[0] == &args[0] {
				out = append([]string(nil), args...)
			}
			out[i] = ""
		}
	}
	return out
}

// Given reports whether the flag named name was given on the command line,
// rather than taking its default or an environment variable.
func Given(ctx *kong.Context, name string) bool {
	for _, p := range ctx.Path {
		if p.Flag != nil && p.Flag.Name == name && !p.Resolved {
			return true
		}
	}
	return false
}

// fillMaps gives each map[string]string flag left nil an empty map, as
// kingpin's StringMap allocated one even when the flag was absent.
// Custom map values stay nil, as kingpin left them.
// Values runs it after kong resets the values and before the actions.
func fillMaps(k *kong.Kong) {
	values(k.Model.Node, func(v *kong.Value) {
		if t := v.Target; t.IsValid() && t.Type() == reflect.TypeOf(map[string]string{}) && t.IsNil() && t.CanSet() {
			t.Set(reflect.MakeMap(t.Type()))
		}
	})
}

// readLikeKingpin makes kong read values the way kingpin did, until restore
// is called.
// kingpin ignored empty environment variables, and those of values given on
// the command line, so a bad variable could not break a command line that
// overrides it.
// It also ignored the defaults of given values, and only split environment
// variables and default lists at newlines, never a given value.
// A list's environment variable was split into lines, without the line
// endings at the end.
// Only the parser's view changes, the environment is left as is.
func readLikeKingpin(k *kong.Kong, given map[*kong.Value]bool) (restore func()) {
	type saved struct {
		envs        []string
		hasDefault  bool
		def         string
		sep, mapSep rune
	}
	changed := map[*kong.Value]saved{}
	values(k.Model.Node, func(v *kong.Value) {
		before := saved{v.Tag.Envs, v.HasDefault, v.Default, v.Tag.Sep, v.Tag.MapSep}
		var keep []string
		for _, e := range v.Tag.Envs {
			if val, ok := os.LookupEnv(e); !ok || val != "" && !given[v] {
				keep = append(keep, e)
			}
		}
		if len(keep) != len(v.Tag.Envs) {
			v.Tag.Envs = keep
			changed[v] = before
		}
		// kingpin split a list's environment variable into lines, ignoring
		// the line endings at the end, so kong gets those lines as a
		// default.
		if text, ok := envValue(v); ok && !given[v] && (v.Tag.Sep == '\n' || v.Tag.MapSep == '\n') {
			if lines := strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"); lines != text {
				v.Tag.Envs, v.HasDefault, v.Default = nil, true, lines
				changed[v] = before
			}
		}
		if given[v] {
			v.HasDefault = false
			if v.Tag.Sep == '\n' {
				v.Tag.Sep = -1
			}
			if v.Tag.MapSep == '\n' {
				v.Tag.MapSep = -1
			}
			changed[v] = before
		}
	})
	return func() {
		for v, s := range changed {
			v.Tag.Envs, v.HasDefault, v.Default, v.Tag.Sep, v.Tag.MapSep = s.envs, s.hasDefault, s.def, s.sep, s.mapSep
		}
	}
}

// MustParse is Parse that stops on errors, like kingpin.MustParse.
// It prints "<program>: error: <message>, try --help" and exits with
// status 1.
//
// kingpin reported this through kingpin.CommandLine, not the application.
// So, as with Fatalf, the name comes from the executable, the message goes
// to the stderr the program started with, and k's Exit is not used.
func MustParse(k *kong.Kong, args []string, uc *UsageContext) string {
	cmd, err := Parse(k, args, uc)
	if err != nil {
		Fatalf("%s, try --help", err)
	}
	return cmd
}

// NoHelpShortFlag removes the -h short form kong gives its help flag, for
// programs whose kingpin help flag had none.
func NoHelpShortFlag() kong.Option {
	return HelpShortFlag(0)
}

// HelpShortFlag gives the help flag the short form kingpin's had, such as
// -H, instead of kong's -h.
func HelpShortFlag(short rune) kong.Option {
	return kong.PostBuild(func(k *kong.Kong) error {
		for _, f := range k.Model.Flags {
			if f.Name == "help" {
				f.Short = short
			}
		}
		return nil
	})
}

// PrintUsage prints the usage of the command args select, as kingpin's
// Application.Usage did.
// It stops the program if kingpin could not have read the command line.
func PrintUsage(k *kong.Kong, args []string, uc *UsageContext) {
	if version == 2 {
		// kingpin v2 read @file arguments here too.
		expanded, err := ExpandArgs(args)
		k.FatalIfErrorf(err)
		args = expanded
	}
	s, err := scanHelp(k, args)
	k.FatalIfErrorf(err)
	k.FatalIfErrorf(usageAt(k.Stdout, k, s.path, uc))
}

// HideHelp hides the help flag from usage, as the program did with kingpin's.
func HideHelp() kong.Option {
	return kong.PostBuild(func(k *kong.Kong) error {
		for _, f := range k.Model.Flags {
			if f.Name == "help" {
				f.Hidden = true
			}
		}
		return nil
	})
}

// HelpEnvar shows an environment variable next to the help flag in usage.
// kingpin's DefaultEnvars gave one to every flag, --help included, but never
// read it, so the parser does not either.
func HelpEnvar(name string) kong.Option {
	return kong.PostBuild(func(k *kong.Kong) error {
		helpEnvars.Store(k.Model, name)
		return nil
	})
}

// helpEnvars maps each application to its help flag's environment variable.
// It cannot go in the flag's own list: kong rewrites that list after the
// options run, and would read the variable.
var helpEnvars sync.Map

// elementActions holds the actions FlagAction and ArgAction registered, by parser.
// kong.Kong has nowhere to keep them, so they stay here for the life of the program.
var elementActions sync.Map

// elementActionSet holds the actions of flags and of arguments, by name.
type elementActionSet struct {
	flags, args map[string][]Action
}

// FlagAction registers an Action callback to run when the named flag is given on the command line.
func FlagAction(name string, fn Action) kong.Option {
	return addElementAction(name, fn, false)
}

// ArgAction registers an Action callback to run when the named positional argument is given on the command line.
func ArgAction(name string, fn Action) kong.Option {
	return addElementAction(name, fn, true)
}

// addElementAction is applied with the other options, before any PostBuild one, so Values knows whether parsing needs its action hook.
func addElementAction(name string, fn Action, arg bool) kong.Option {
	return kong.OptionFunc(func(k *kong.Kong) error {
		if fn == nil {
			return nil
		}
		v, _ := elementActions.LoadOrStore(k, &elementActionSet{flags: map[string][]Action{}, args: map[string][]Action{}})
		set := v.(*elementActionSet)
		actions := set.flags
		if arg {
			actions = set.args
		}
		actions[name] = append(actions[name], fn)
		return nil
	})
}

type flagActioner interface {
	FlagActions() map[string][]Action
}

type argActioner interface {
	ArgActions() map[string][]Action
}

var (
	flagActionerType = reflect.TypeOf((*flagActioner)(nil)).Elem()
	argActionerType  = reflect.TypeOf((*argActioner)(nil)).Elem()
)

// mayHaveActions reports whether k registered actions or one of cmds may give some, so a parse with none can skip them altogether.
func mayHaveActions(k *kong.Kong, cmds []*kong.Node) bool {
	if _, ok := elementActions.Load(k); ok {
		return true
	}
	for _, n := range cmds {
		if n.Target.IsValid() && givesActions(n.Target.Type()) {
			return true
		}
	}
	return false
}

// givesActions reports whether a command struct of type t has FlagActions or ArgActions methods, itself or in a struct it embeds with an embed tag.
// It looks at types only, so it may answer yes for a nil embedded pointer that collectNodeActions skips.
// outer lists the structs t is embedded in, so a struct embedding itself through a pointer kong ignores is only looked at once.
func givesActions(t reflect.Type, outer ...reflect.Type) bool {
	pt := t
	if t.Kind() != reflect.Pointer {
		pt = reflect.PointerTo(t)
	}
	if pt.Implements(flagActionerType) || pt.Implements(argActionerType) {
		return true
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	for _, o := range outer {
		if o == t {
			return false
		}
	}
	for i := 0; i < t.NumField(); i++ {
		if f := t.Field(i); taggedEmbed(f) && givesActions(f.Type, append(outer, t)...) {
			return true
		}
	}
	return false
}

// taggedEmbed reports whether kong merges the flags and arguments of field f into its command, because of an embed tag.
func taggedEmbed(f reflect.StructField) bool {
	if f.Anonymous || !f.IsExported() {
		return false
	}
	if raw, ok := f.Tag.Lookup("kong"); ok {
		if raw == "-" {
			return false
		}
		if hasKongTagKey(raw, "embed") {
			return true
		}
	}
	_, ok := f.Tag.Lookup("embed")
	return ok
}

// hasKongTagKey reports whether a kong:"..." struct tag contains key outside single-quoted values.
func hasKongTagKey(raw, want string) bool {
	inQuote := false
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i < len(raw) {
			if raw[i] == '\'' && (i == 0 || raw[i-1] != '\\') {
				inQuote = !inQuote
				continue
			}
			if inQuote || raw[i] != ',' {
				continue
			}
		}
		item := strings.TrimSpace(raw[start:i])
		if k, _, _ := strings.Cut(item, "="); strings.TrimSpace(k) == want {
			return true
		}
		start = i + 1
	}
	return false
}

// collectNodeActions adds the actions the command struct v gives through its FlagActions and ArgActions methods to flags and args.
func collectNodeActions(v reflect.Value, flags, args map[string][]Action) {
	if !v.IsValid() {
		return
	}
	ptr := v
	if ptr.Kind() != reflect.Pointer && ptr.CanAddr() {
		ptr = ptr.Addr()
	}
	if ptr.CanInterface() {
		if fa, ok := ptr.Interface().(flagActioner); ok {
			mergeActions(flags, fa.FlagActions())
		}
		if aa, ok := ptr.Interface().(argActioner); ok {
			mergeActions(args, aa.ArgActions())
		}
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		if taggedEmbed(t.Field(i)) {
			collectNodeActions(v.Field(i), flags, args)
		}
	}
}

func mergeActions(dst, src map[string][]Action) {
	for name, list := range src {
		dst[name] = append(dst[name], list...)
	}
}

// pendingElementState runs the actions of one parse.
type pendingElementState struct {
	flags, args map[string][]Action
	pctx        *ParseContext
	// elements keeps the scanned elements, even if an action changes pctx.Elements.
	elements ParseElements
	consumed []bool
	// queued lists the elements of each flag and argument, in command-line order, until their actions run.
	queued    map[*kong.Value][]int
	actionErr error
}

// pendingActions holds the state of the parse in progress, by parser.
var pendingActions sync.Map

// prepareElementActions gathers the actions of the command line scanned found, or returns nil if there are none.
func prepareElementActions(a *Application, k *kong.Kong, scanned *checker) *pendingElementState {
	if !mayHaveActions(k, scanned.path) {
		return nil
	}
	s := &pendingElementState{flags: map[string][]Action{}, args: map[string][]Action{}}
	if v, ok := elementActions.Load(k); ok {
		set := v.(*elementActionSet)
		mergeActions(s.flags, set.flags)
		mergeActions(s.args, set.args)
	}
	for _, n := range scanned.path {
		collectNodeActions(n.Target, s.flags, s.args)
	}
	if len(s.flags) == 0 && len(s.args) == 0 {
		return nil
	}
	s.pctx = newParseContext(a, scanned)
	s.elements = scanned.elements
	s.consumed = make([]bool, len(s.elements))
	s.queued = map[*kong.Value][]int{}
	for i, el := range s.elements {
		switch {
		case el.OneOf.Flag != nil:
			v := el.OneOf.Flag.flag.Value
			s.queued[v] = append(s.queued[v], i)
		case el.OneOf.Arg != nil:
			v := el.OneOf.Arg.arg
			s.queued[v] = append(s.queued[v], i)
		}
	}
	return s
}

func (s *pendingElementState) runElement(i int) error {
	s.consumed[i] = true
	el := s.elements[i]
	var list []Action
	switch {
	case el.OneOf.Flag != nil:
		list = s.flags[el.OneOf.Flag.flag.Name]
	case el.OneOf.Arg != nil:
		list = s.args[el.OneOf.Arg.arg.Name]
	}
	for _, fn := range list {
		if fn == nil {
			continue
		}
		if err := callAction(fn, el, s.pctx); err != nil {
			s.actionErr = err
			return err
		}
	}
	return nil
}

func (s *pendingElementState) runRemaining() error {
	for i := range s.elements {
		if s.consumed[i] {
			continue
		}
		if err := s.runElement(i); err != nil {
			return err
		}
	}
	return nil
}

// runPendingElementAction runs flag and argument actions in command-line order while kong applies the parsed path, so a flag's action can reject input before a later command's AfterApply hook runs.
func runPendingElementAction(ctx *kong.Context, path *kong.Path) error {
	if path == nil || path.Resolved {
		return nil
	}
	v, ok := pendingActions.Load(ctx.Kong)
	if !ok {
		return nil
	}
	s := v.(*pendingElementState)
	switch {
	case path.Flag != nil:
		// Each time a flag is given gets a path entry of its own.
		if q := s.queued[path.Flag.Value]; len(q) > 0 {
			s.queued[path.Flag.Value] = q[1:]
			return s.runElement(q[0])
		}
	case path.Positional != nil:
		// A positional argument gets a single path entry, even when it takes several values.
		q := s.queued[path.Positional]
		delete(s.queued, path.Positional)
		for _, i := range q {
			if err := s.runElement(i); err != nil {
				return err
			}
		}
	}
	return nil
}

// HelpPrinter returns a kong help printer rendering kingpin's usage, for
// parsers whose --help kong handles itself.
func HelpPrinter(uc *UsageContext) kong.HelpPrinter {
	return func(_ kong.HelpOptions, ctx *kong.Context) error {
		return Usage(ctx.Stdout, ctx.Kong, ctx, uc)
	}
}

// versionFlagAt finds the application's version flag in args, returning its position and the flag, or -1 and nil.
func versionFlagAt(k *kong.Kong, args []string) (int, *kong.Flag) {
	shortFlags := map[rune]*kong.Flag{}
	for _, f := range k.Model.Flags {
		if f.Short != 0 {
			shortFlags[f.Short] = f
		}
	}
	for _, f := range k.Model.Flags {
		if !isVersionFlag(f) {
			continue
		}
		for i, a := range args {
			if a == "--"+f.Name {
				return i, f
			}
			if f.Short == 0 || !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") || len(a) < 2 {
				continue
			}
			for _, r := range a[1:] {
				if r == f.Short {
					return i, f
				}
				sf, ok := shortFlags[r]
				if !ok || !valueless(sf) {
					break
				}
			}
		}
	}
	return -1, nil
}

func isVersionFlag(f *kong.Flag) bool {
	return f.Target.Type() == reflect.TypeOf(kong.VersionFlag(false))
}

func isHelpCommand(n *kong.Node) bool {
	if !n.Target.IsValid() || !n.Target.CanAddr() {
		return false
	}
	_, ok := n.Target.Addr().Interface().(*HelpCommand)
	return ok
}

// stripFlags drops the help and version flags from args, up to "--", when Exit returned instead of terminating, so kong doesn't print them or call Exit a second time.
// The flags s found in scope tell which arguments are flag values.
func stripFlags(k *kong.Kong, s *checker, args []string, dropHelp, dropVersion bool) []string {
	dropLong := map[string]bool{}
	dropShort := map[rune]bool{}
	for _, f := range k.Model.Flags {
		if dropHelp && f.Name == "help" || dropVersion && isVersionFlag(f) {
			dropLong[f.Name] = true
			if f.Short != 0 {
				dropShort[f.Short] = true
			}
		}
	}
	out := make([]string, 0, len(args))
	expectVal := false
	for i, a := range args {
		switch {
		case expectVal:
			expectVal = false
			out = append(out, a)
		case a == "--":
			return append(out, args[i:]...)
		case strings.HasPrefix(a, "--"):
			name, _, hasEq := strings.Cut(a[2:], "=")
			if dropLong[name] {
				continue
			}
			if f, ok := s.long[name]; ok && !hasEq && !valueless(f) {
				expectVal = true
			}
			out = append(out, a)
		case strings.HasPrefix(a, "-") && len(a) > 1:
			var kept strings.Builder
			rest := a[1:]
			for idx := 0; idx < len(rest); {
				r, size := utf8.DecodeRuneInString(rest[idx:])
				if dropShort[r] {
					idx += size
					continue
				}
				if f, ok := s.short[rest[idx:idx+size]]; ok && !valueless(f) {
					kept.WriteString(rest[idx:])
					if idx+size == len(rest) {
						expectVal = true
					}
					break
				}
				kept.WriteString(rest[idx : idx+size])
				idx += size
			}
			if kept.Len() > 0 {
				out = append(out, "-"+kept.String())
			}
		default:
			out = append(out, a)
		}
	}
	return out
}

func without(args []string, drop string) []string {
	var out []string
	for _, a := range args {
		if a != drop {
			out = append(out, a)
		}
	}
	return out
}

// alwaysStdout is where completion output and, in kingpin v2, long help and
// man pages go.
// kingpin wrote them to the process's standard output, whatever writers the
// application had.
func alwaysStdout(*kong.Kong) io.Writer {
	return os.Stdout
}

// ExpandArgs replaces each @file argument before "--" with the lines of that
// file, as kingpin v2 did.
// Lines starting with # are skipped, and so are blank lines since v2.3.0.
// The lines read can themselves be @file arguments.
func ExpandArgs(args []string) ([]string, error) {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...), nil
		}
		if !strings.HasPrefix(a, "@") {
			out = append(out, a)
			continue
		}
		lines, err := argsFromFile(a[1:])
		if err != nil {
			return nil, err
		}
		rest, err := ExpandArgs(append(lines, args[i+1:]...))
		if err != nil {
			return nil, err
		}
		return append(out, rest...), nil
	}
	return out, nil
}

func argsFromFile(name string) ([]string, error) {
	if name == "" {
		return nil, errors.New("expected @ file to expand arguments from")
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("failed to open arguments file %q: %s", name, err)
	}
	defer f.Close()
	var out []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") || !legacy && strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read arguments from %q: %s", name, err)
	}
	return out, nil
}

// UsageToStderr sends the parser's standard output to standard error, where
// kingpin v2 printed help and the version.
// Errors already go there.
func UsageToStderr() kong.Option {
	return kong.Writers(os.Stderr, os.Stderr)
}

func pickStatus(v2, v3 int) int {
	if version == 2 {
		return v2
	}
	return v3
}

// isPath reports whether v holds an existing file or directory.
func isPath(v *kong.Value) bool {
	return v.Tag.Type == "existingfile" || v.Tag.Type == "existingdir"
}

// checkDefault checks the environment variable or, failing that, the
// default of a value missing from the command line.
// An empty default counts.
func checkDefault(v *kong.Value) error {
	text, fromEnv := envValue(v)
	ok := fromEnv
	if !ok {
		text, ok = v.Default, v.HasDefault
	}
	if !ok {
		return nil
	}
	for _, t := range valueParts(v, text) {
		if err := checkValue(v, t); err != nil {
			return err
		}
		if fromEnv || !emptyEnumDefault(v) {
			if err := checkEnumValue(v, t); err != nil {
				return err
			}
		}
	}
	return nil
}
