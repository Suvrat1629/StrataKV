package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"stratakv/sql"
	"stratakv/table"
)

const banner = `stratakv — type help for available commands`

const helpText = `Available commands:
  help           show this message
  tables         list all tables in the database
  schema <name>  show the structure of a table
  clear          clear the screen
  exit / quit    exit the REPL

  Any other input is executed as SQL.`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: stratakv <db-file>")
		os.Exit(1)
	}

	db := &table.DB{Path: os.Args[1]}
	if err := db.Open(); err != nil {
		fmt.Fprintf(os.Stderr, "Error opening DB: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	interactive := isTerminal(os.Stdin)
	if interactive {
		fmt.Println(banner)
	}

	scanner := bufio.NewScanner(os.Stdin)
	for {
		if interactive {
			fmt.Print("stratakv> ")
		}
		if !scanner.Scan() {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		// Dispatch: strip a leading dot if present, then match known commands.
		// Without a dot, unknown words fall through to SQL.
		hasDot := strings.HasPrefix(line, ".")
		normalized := strings.TrimPrefix(line, ".")
		parts := strings.Fields(normalized)
		if len(parts) == 0 {
			continue
		}
		cmd := strings.ToLower(parts[0])

		switch cmd {
		case "help":
			fmt.Println(helpText)
		case "exit", "quit":
			if interactive {
				fmt.Println("Bye.")
			}
			return
		case "clear":
			fmt.Print("\033[2J\033[H")
		case "tables":
			runTables(db)
		case "schema":
			name := ""
			if len(parts) > 1 {
				name = parts[1]
			}
			runSchema(db, name)
		default:
			if hasDot {
				fmt.Printf("Unknown command: %s (try help)\n", cmd)
				continue
			}
			// Not a meta-command — run as SQL.
			runSQL(db, line)
		}
	}

	if interactive {
		fmt.Println()
	}
}

func runSQL(db *table.DB, line string) {
	firstWord := ""
	if fields := strings.Fields(line); len(fields) > 0 {
		firstWord = strings.ToUpper(fields[0])
	}

	result, err := sql.Execute(db, line)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	switch firstWord {
	case "SELECT":
		printTable(result.Rows)
	case "CREATE":
		fmt.Println("OK")
	default: // INSERT, UPDATE, DELETE
		n := result.Affected
		if n == 1 {
			fmt.Println("OK, 1 row affected")
		} else {
			fmt.Printf("OK, %d rows affected\n", n)
		}
	}
}

func runTables(db *table.DB) {
	names, err := db.ListTables()
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	if len(names) == 0 {
		fmt.Println("(no tables)")
		return
	}
	for _, name := range names {
		fmt.Println(name)
	}
}

func runSchema(db *table.DB, name string) {
	if name == "" {
		fmt.Println("Usage: schema <table>")
		return
	}
	tdef, err := db.TableDef(name)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	pkSet := make(map[string]bool, len(tdef.Indexes[0]))
	for _, col := range tdef.Indexes[0] {
		pkSet[col] = true
	}

	// Build index membership map for secondary indexes.
	indexedCols := make(map[string]bool)
	for _, idx := range tdef.Indexes[1:] {
		for _, col := range idx {
			indexedCols[col] = true
		}
	}

	fmt.Printf("Table: %s\n", tdef.Name)
	fmt.Println("Columns:")
	for i, col := range tdef.Cols {
		typName := typeName(tdef.Types[i])
		tags := ""
		if pkSet[col] {
			tags = "  [pk]"
		} else if indexedCols[col] {
			tags = "  [indexed]"
		}
		fmt.Printf("  %-16s %s%s\n", col, typName, tags)
	}

	fmt.Printf("Primary key: (%s)\n", strings.Join(tdef.Indexes[0], ", "))

	if len(tdef.Indexes) > 1 {
		fmt.Println("Secondary indexes:")
		for _, idx := range tdef.Indexes[1:] {
			fmt.Printf("  (%s)\n", strings.Join(idx, ", "))
		}
	}
}

func typeName(t uint32) string {
	switch t {
	case table.TYPE_INT64:
		return "INT64"
	case table.TYPE_BYTES:
		return "BYTES"
	default:
		return "UNKNOWN"
	}
}

// --- Table printing ---

func printTable(rows []table.Record) {
	if len(rows) == 0 {
		fmt.Println("(0 rows)")
		return
	}

	cols := rows[0].Cols

	widths := make([]int, len(cols))
	for i, col := range cols {
		widths[i] = len(col)
	}
	for _, row := range rows {
		for i, col := range cols {
			if v := row.Get(col); v != nil {
				if w := len(formatValue(*v)); w > widths[i] {
					widths[i] = w
				}
			}
		}
	}

	sep := buildSep(widths)

	fmt.Println(sep)
	fmt.Print("|")
	for i, col := range cols {
		fmt.Printf(" %-*s |", widths[i], col)
		_ = i
	}
	fmt.Println()
	fmt.Println(sep)

	for _, row := range rows {
		fmt.Print("|")
		for i, col := range cols {
			v := row.Get(col)
			s := ""
			if v != nil {
				s = formatValue(*v)
			}
			if v != nil && v.Type == table.TYPE_INT64 {
				fmt.Printf(" %*s |", widths[i], s)
			} else {
				fmt.Printf(" %-*s |", widths[i], s)
			}
			_ = i
		}
		fmt.Println()
	}

	fmt.Println(sep)
	n := len(rows)
	if n == 1 {
		fmt.Println("(1 row)")
	} else {
		fmt.Printf("(%d rows)\n", n)
	}
}

func formatValue(v table.Value) string {
	switch v.Type {
	case table.TYPE_INT64:
		return fmt.Sprintf("%d", v.I64)
	case table.TYPE_BYTES:
		return string(v.Str)
	default:
		return "?"
	}
}

func buildSep(widths []int) string {
	var sb strings.Builder
	sb.WriteByte('+')
	for _, w := range widths {
		for range w + 2 {
			sb.WriteByte('-')
		}
		sb.WriteByte('+')
	}
	return sb.String()
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
