package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// A small full-screen terminal UI: arrow-key menus and line inputs in raw
// mode, and a normal (cooked) terminal while actions print their output.
// It reads from /dev/tty when stdin is not a terminal, so the menu also
// works right after "curl ... | sudo bash".

var errNoTTY = errors.New("no terminal available")

type tui struct {
	in  *os.File
	r   *bufio.Reader
	fd  int
	raw *term.State // saved cooked state while in raw mode
}

func openTUI() (*tui, error) {
	in := os.Stdin
	if !term.IsTerminal(int(in.Fd())) {
		f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
		if err != nil {
			return nil, errNoTTY
		}
		in = f
	}
	if !term.IsTerminal(int(in.Fd())) {
		return nil, errNoTTY
	}
	return &tui{in: in, r: bufio.NewReader(in), fd: int(in.Fd())}, nil
}

func (t *tui) close() {
	t.cooked()
	fmt.Print("\x1b[?25h")
	if t.in != os.Stdin {
		t.in.Close()
	}
}

func (t *tui) rawMode() {
	if t.raw == nil {
		if st, err := term.MakeRaw(t.fd); err == nil {
			t.raw = st
		}
	}
}

func (t *tui) cooked() {
	if t.raw != nil {
		term.Restore(t.fd, t.raw)
		t.raw = nil
	}
}

// write prints s, translating newlines while the terminal is raw.
func (t *tui) write(s string) {
	if t.raw != nil {
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	fmt.Print(s)
}

func (t *tui) width() int {
	if w, _, err := term.GetSize(t.fd); err == nil && w > 20 {
		return w
	}
	return 80
}

func (t *tui) height() int {
	if _, h, err := term.GetSize(t.fd); err == nil && h > 5 {
		return h
	}
	return 24
}

// clearScreen keeps the scrollback, so earlier output (like the panel
// password from the installer) can still be scrolled to.
func clearScreen() string { return "\x1b[H\x1b[2J" }

type key int

const (
	keyNone key = iota
	keyUp
	keyDown
	keyEnter
	keyRight
	keyLeft // ←: back in a menu, ignored while typing
	keyHome
	keyEnd
	keyPgUp
	keyPgDn
	keyBack  // Esc
	keyQuit  // Ctrl+C
	keyRune  // printable
	keyErase // Backspace inside an input
)

// escWait is how long a lone Esc waits for the rest of an arrow key's
// sequence. Over SSH on a slow or distant link the Esc byte often arrives
// on its own; taken as Esc, ↑ and ↓ went back a screen instead of moving.
const escWait = 200 * time.Millisecond

// readKey decodes one keypress. A lone Esc is told apart from an arrow
// sequence by whether more bytes arrive with it, or right after it.
func (t *tui) readKey() (key, rune) {
	b, err := t.r.ReadByte()
	if err != nil {
		return keyQuit, 0
	}
	switch b {
	case 3, 4: // Ctrl+C, Ctrl+D
		return keyQuit, 0
	case '\r', '\n':
		return keyEnter, 0
	case 127, 8:
		return keyErase, 0
	case 27:
		if t.r.Buffered() == 0 && !inputWithin(t.fd, escWait) {
			return keyBack, 0
		}
		b2, _ := t.r.ReadByte()
		if b2 != '[' && b2 != 'O' {
			return keyNone, 0
		}
		b3, _ := t.r.ReadByte()
		// Longer sequences: "\x1b[5~" (PgUp), "\x1b[1;5A" (Ctrl+↑)...
		num, first := 0, true // the first parameter
		for b3 >= '0' && b3 <= '9' || b3 == ';' {
			if b3 == ';' {
				first = false
			} else if first {
				num = num*10 + int(b3-'0')
			}
			b3, _ = t.r.ReadByte()
		}
		switch b3 {
		case 'A':
			return keyUp, 0
		case 'B':
			return keyDown, 0
		case 'C':
			return keyRight, 0
		case 'D':
			return keyLeft, 0
		case 'H':
			return keyHome, 0
		case 'F':
			return keyEnd, 0
		case '~':
			switch num {
			case 1, 7:
				return keyHome, 0
			case 4, 8:
				return keyEnd, 0
			case 5:
				return keyPgUp, 0
			case 6:
				return keyPgDn, 0
			}
		}
		return keyNone, 0
	}
	if b < 32 {
		return keyNone, 0
	}
	t.r.UnreadByte()
	r, _, err := t.r.ReadRune()
	if err != nil || r == utf8.RuneError {
		return keyNone, 0
	}
	return keyRune, r
}

type item struct {
	label string
	hint  string
	off   bool // shown dimmed, not selectable
}

// step moves sel by dir to the next selectable item, wrapping around the
// ends; sel stays where it is when nothing else can be selected.
func step(items []item, sel, dir int) int {
	n := len(items)
	for i := 1; i <= n; i++ {
		j := ((sel+dir*i)%n + n) % n
		if !items[j].off {
			return j
		}
	}
	return sel
}

// jump moves sel by n items (PgUp/PgDn), stopping at the ends, to the
// nearest selectable item.
func jump(items []item, sel, n int) int {
	j := min(max(sel+n, 0), len(items)-1)
	dir := 1
	if n < 0 {
		dir = -1
	}
	for _, d := range []int{dir, -dir} {
		for k := j; k >= 0 && k < len(items); k += d {
			if !items[k].off {
				return k
			}
		}
	}
	return sel
}

// chooseBelow is the lines choose draws under the items: a blank line
// and the key help.
const chooseBelow = 2

// choose shows a menu and returns the chosen index, -1 to go back or -2
// for ctrl+c. ↑↓ (and k/j) move and wrap around, PgUp/PgDn/Home/End
// jump, digits pick an item (two digits when there are ten or more), and
// 0, q, ← or Esc go back. A list taller than the terminal scrolls; the
// header is left out first when there is no room for it.
func (t *tui) choose(header, title string, items []item, sel int) int {
	t.rawMode()
	t.write("\x1b[?25l")
	defer t.write("\x1b[?25h")
	if len(items) == 0 {
		t.write(clearScreen() + header + "\n " + bold(title) + "\n\n   " + dim("nothing here") + "\n\n " + dim("any key to go back") + "\n")
		if k, _ := t.readKey(); k == keyQuit {
			return -2
		}
		return -1
	}
	if sel < 0 || sel >= len(items) {
		sel = 0
	}
	if items[sel].off {
		sel = step(items, sel, 1)
	}
	labelW := 0
	for _, it := range items {
		labelW = max(labelW, utf8.RuneCountInString(it.label))
	}
	numbered := len(items) >= 10 // then every item gets a number
	top := 0                     // first item shown when the list scrolls
	for {
		h, w := t.height(), t.width()
		head := header
		above := strings.Count(head, "\n") + 3 // "\n title\n\n"
		if above+len(items)+chooseBelow >= h {
			// No room for the status header: keep its first two lines
			// (the blank line and the product line).
			if ls := strings.SplitAfter(header, "\n"); len(ls) > 2 {
				head = ls[0] + ls[1] + "\n"
			}
			above = strings.Count(head, "\n") + 3
		}
		rows := len(items)
		scroll := above+rows+chooseBelow >= h
		if scroll {
			rows = max(3, h-above-chooseBelow-1-2) // two lines for "↑ more" and "↓ more"
			if sel < top {
				top = sel
			}
			if sel >= top+rows {
				top = sel - rows + 1
			}
			top = min(max(top, 0), len(items)-rows)
		} else {
			top = 0
		}

		var b strings.Builder
		b.WriteString(clearScreen())
		b.WriteString(head)
		b.WriteString("\n " + bold(title) + "\n\n")
		if scroll {
			if top > 0 {
				b.WriteString("   " + dim(fmt.Sprintf("↑ %d more", top)) + "\n")
			} else {
				b.WriteString("\n")
			}
		}
		for i := top; i < top+rows; i++ {
			it := items[i]
			num := "   "
			if numbered || i < 9 {
				num = fmt.Sprintf("%2d ", i+1)
			}
			label := it.label + strings.Repeat(" ", labelW-utf8.RuneCountInString(it.label))
			hint := ""
			if it.hint != "" && w > labelW+20 {
				hint = "  " + truncate(it.hint, w-labelW-14)
			}
			switch {
			case it.off:
				b.WriteString("   " + dim(num+label+hint) + "\n")
			case i == sel:
				b.WriteString(" " + accent("❯ ") + accent(num) + bold(label) + dim(hint) + "\n")
			default:
				b.WriteString("   " + dim(num) + label + dim(hint) + "\n")
			}
		}
		if scroll {
			if rest := len(items) - top - rows; rest > 0 {
				b.WriteString("   " + dim(fmt.Sprintf("↓ %d more", rest)) + "\n")
			} else {
				b.WriteString("\n")
			}
		}
		b.WriteString("\n " + dim("↑↓ move   enter select   ← / esc back   ctrl+c quit") + "\n")
		t.write(b.String())

		k, r := t.readKey()
		switch k {
		case keyUp:
			sel = step(items, sel, -1)
		case keyDown:
			sel = step(items, sel, 1)
		case keyPgUp:
			sel = jump(items, sel, -max(1, rows-1))
		case keyPgDn:
			sel = jump(items, sel, max(1, rows-1))
		case keyHome:
			sel = jump(items, 0, 0)
		case keyEnd:
			sel = jump(items, len(items)-1, 0)
		case keyEnter, keyRight:
			if !items[sel].off {
				return sel
			}
		case keyBack, keyLeft, keyErase:
			return -1
		case keyQuit:
			return -2
		case keyRune:
			switch {
			case r == 'q' || r == '0':
				return -1
			case r >= '1' && r <= '9':
				n := int(r - '0')
				// With ten or more items a digit that can start a two-digit
				// number waits briefly for the second digit. Two digits that
				// name no item are a pick and the next screen's first key.
				if n*10 <= len(items) && (t.r.Buffered() > 0 || inputWithin(t.fd, 700*time.Millisecond)) {
					if b2, err := t.r.ReadByte(); err == nil {
						if n2 := n*10 + int(b2-'0'); b2 >= '0' && b2 <= '9' && n2 <= len(items) && !items[n2-1].off {
							n = n2
						} else {
							t.r.UnreadByte()
						}
					}
				}
				if i := n - 1; i < len(items) && !items[i].off {
					return i
				}
			case r == 'k':
				sel = step(items, sel, -1)
			case r == 'j':
				sel = step(items, sel, 1)
			}
		}
	}
}

func truncate(s string, n int) string {
	if n < 4 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// input reads a line with a default. ok is false when the user cancels
// (Esc or Ctrl+C). validate may reject the value with a message.
func (t *tui) input(label, def string, validate func(string) error) (string, bool) {
	t.rawMode()
	for {
		prompt := " " + accent("›") + " " + label
		if def != "" {
			prompt += " " + dim("["+def+"]")
		}
		t.write(prompt + ": ")
		var buf []rune
	read:
		for {
			k, r := t.readKey()
			switch k {
			case keyEnter:
				t.write("\n")
				break read
			case keyBack, keyQuit:
				t.write("\n")
				return "", false
			case keyErase:
				if len(buf) > 0 {
					buf = buf[:len(buf)-1]
					t.write("\b \b")
				}
			case keyRune:
				buf = append(buf, r)
				t.write(string(r))
			}
		}
		v := strings.TrimSpace(string(buf))
		if v == "" {
			v = def
		}
		if validate != nil {
			if err := validate(v); err != nil {
				t.write("   " + red("✗ "+err.Error()) + "\n")
				continue
			}
		}
		return v, true
	}
}

func (t *tui) confirm(question string, def bool) bool {
	d := "y/N"
	if def {
		d = "Y/n"
	}
	v, ok := t.input(question+" "+dim("("+d+")"), "", nil)
	if !ok {
		return false
	}
	switch strings.ToLower(v) {
	case "":
		return def
	case "y", "yes":
		return true
	}
	return false
}

// page clears the screen and runs fn on a normal terminal, then waits for a
// key so its output can be read.
func (t *tui) page(header, title string, fn func() error) {
	t.cooked()
	fmt.Print(clearScreen() + header)
	fmt.Println(" " + bold(title))
	if err := fn(); err != nil {
		fmt.Println()
		bad("%v", err)
	}
	t.pause()
}

func (t *tui) pause() {
	t.rawMode()
	t.write("\n " + dim("press any key to continue") + " ")
	t.readKey()
	t.write("\n")
}
