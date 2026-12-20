package cli

import (
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/entireio/cli/cmd/entire/cli/palette"
	"golang.org/x/term"
)

type activityStyles struct {
	colorEnabled bool
	width        int

	bold    lipgloss.Style
	dim     lipgloss.Style
	label   lipgloss.Style
	value   lipgloss.Style
	unit    lipgloss.Style
	desc    lipgloss.Style
	repoNm  lipgloss.Style
	commitH lipgloss.Style
	commitM lipgloss.Style
	add     lipgloss.Style
	del     lipgloss.Style
	muted   lipgloss.Style
}

// getFullTerminalWidth returns the terminal width without the 80-char cap
// used by other commands. Activity benefits from wide output for bar charts.
func getFullTerminalWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
			return width
		}
	}
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		if f == nil {
			continue
		}
		if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
			return width
		}
	}
	return 80
}

func newActivityStyles(w io.Writer) activityStyles {
	useColor := shouldUseColor(w)
	width := getFullTerminalWidth(w)

	s := activityStyles{
		colorEnabled: useColor,
		width:        width,
	}

	if useColor {
		s.bold = lipgloss.NewStyle().Bold(true)
		s.dim = lipgloss.NewStyle().Faint(true)
		s.label = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted)).Bold(true)
		s.value = lipgloss.NewStyle().Bold(true)
		s.unit = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted))
		s.desc = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted))
		s.repoNm = lipgloss.NewStyle() // default fg: inverts with terminal theme
		s.commitH = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted))
		s.commitM = lipgloss.NewStyle().Bold(true)
		s.add = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Success))
		s.del = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Error))
		s.muted = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted))
	}

	return s
}

func (s activityStyles) render(style lipgloss.Style, text string) string {
	if !s.colorEnabled {
		return text
	}
	return style.Render(text)
}

func (s activityStyles) renderAgent(agentID, text string) string {
	if !s.colorEnabled {
		return text
	}
	display := agentDisplayFor(agentID)
	return lipgloss.NewStyle().Foreground(lipgloss.Color(display.Color)).Render(text)
}

type agentDisplay struct {
	Label string
	Color string // agent brand color (hex); lipgloss resolves to the terminal's profile
	Char  rune   // block character for bar charts
}

// Agent colors are the per-agent brand colors from entire.io (dark-mode CSS
// variables, Tailwind 400-level). This is a deliberate exception to the CLI's
// base16 palette: there are more agents than base16 has distinct hues, so
// collapsing them onto ANSI slots makes neighboring agents indistinguishable
// in bar charts and legends. We keep the hex values so each agent stays
// recognizable; lipgloss resolves them to the best representation for the
// terminal's color profile. The non-brand "unknown" fallback uses muted gray.
var agentDisplayMap = map[string]agentDisplay{
	activityAgentClaude:      {Label: "Claude Code", Color: "#fb923c", Char: '▓'}, // orange-400
	activityAgentGemini:      {Label: "Gemini", Color: "#60a5fa", Char: '▓'},      // blue-400
	activityAgentAmp:         {Label: "Amp", Color: "#f87171", Char: '▓'},         // red-400
	activityAgentCodex:       {Label: "Codex", Color: "#818cf8", Char: '▓'},       // indigo-400
	activityAgentOpencode:    {Label: "OpenCode", Color: "#22d3ee", Char: '▓'},    // cyan-400
	activityAgentCopilot:     {Label: "Copilot", Color: "#a78bfa", Char: '▓'},     // violet-400
	activityAgentPi:          {Label: "Pi", Color: "#fbbf24", Char: '▓'},          // amber-400
	activityAgentCursor:      {Label: "Cursor", Color: "#38bdf8", Char: '▓'},      // sky-400
	activityAgentDroid:       {Label: "Droid", Color: "#f472b6", Char: '▓'},       // pink-400
	activityAgentKiro:        {Label: "Kiro", Color: "#c084fc", Char: '▓'},        // purple-400
	activityAgentAntigravity: {Label: "Antigravity", Color: "#2dd4bf", Char: '▓'}, // teal-400
	activityAgentGoose:       {Label: "Goose", Color: "#a3e635", Char: '▓'},       // lime-400
	activityAgentUnknown:     {Label: "Unknown", Color: palette.Muted, Char: externalAgentBarChar},
}

// agentKey is the built-in agent ID for raw, or raw itself for an agent Entire
// does not know (an external agent), so each keeps its own name.
func agentKey(raw string) string {
	if id := normalizeAgentString(raw); id != agentUnknown {
		return id
	}
	// The CLI itself records an unidentified agent as "Unknown"
	// (agent.AgentTypeUnknown); any casing of it is the unknown bucket.
	if name := externalAgentName(raw); name != "" && !strings.EqualFold(name, agentUnknown) {
		return name
	}
	return agentUnknown
}

// externalAgentBarChar fills the bar segment of an agent without its own
// colour (external agents and Unknown). It differs from the bar's empty track
// ('░') so their share stays visible without colour.
const externalAgentBarChar = '▒'

// maxExternalAgentNameRunes caps a self-reported name before it is cleaned and
// measured, so an absurdly long one cannot stall rendering.
const maxExternalAgentNameRunes = 256

// zeroWidthJoiner joins emoji sequences, so it is kept inside a name.
const zeroWidthJoiner = '\u200d'

// externalAgentName is raw without control or invisible format characters
// (bidi controls, zero-width spaces, BOM, soft hyphens), trimmed. External
// agent names are self-reported, so escape sequences must not reach the
// terminal, and the web and API clean names the same way.
func externalAgentName(raw string) string {
	if runes := []rune(raw); len(runes) > maxExternalAgentNameRunes {
		raw = string(runes[:maxExternalAgentNameRunes])
	}
	return strings.TrimFunc(terminalSafe(raw), func(r rune) bool {
		return unicode.IsSpace(r) || r == zeroWidthJoiner
	})
}

// terminalSafe drops control and invisible format characters (escape
// sequences, bidi controls, zero-width spaces, BOM, soft hyphens) from text
// another user or agent supplied, keeping the joiner emoji sequences need.
func terminalSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != zeroWidthJoiner) {
			return -1
		}
		return r
	}, s)
}

// agentCounts re-keys counts by agentKey, so raw names that clean to the same
// agent (or to a built-in) are counted once, and merges external names that
// differ only in case.
func agentCounts(counts map[string]int) map[string]int {
	out := make(map[string]int, len(counts))
	for raw, count := range counts {
		out[agentKey(raw)] += count
	}
	return mergeCaseVariants(out)
}

// mergeCaseVariants folds agent keys that differ only in case into one key,
// spelled the way most of the counts spell it (ties go to the smaller
// spelling), as entire-api does for its chart series. Built-in IDs are left
// alone: Unicode case folding maps names such as "\u212airo" (Kelvin sign) onto
// a built-in ID, and a self-reported name must not take over that agent's
// share.
func mergeCaseVariants(counts map[string]int) map[string]int {
	type variants struct {
		total, bestCount int
		best             string
	}
	out := make(map[string]int, len(counts))
	groups := make(map[string]*variants, len(counts))
	for key, count := range counts {
		if _, builtIn := agentDisplayMap[key]; builtIn {
			out[key] += count
			continue
		}
		folded := strings.ToLower(key)
		g, ok := groups[folded]
		if !ok {
			g = &variants{}
			groups[folded] = g
		}
		g.total += count
		if g.best == "" || count > g.bestCount || (count == g.bestCount && key < g.best) {
			g.best, g.bestCount = key, count
		}
	}
	for _, g := range groups {
		out[g.best] += g.total
	}
	return out
}

// maxExternalAgentLabelWidth bounds an external agent's self-reported name so
// a long one cannot push session and commit rows past the terminal width.
const maxExternalAgentLabelWidth = 24

// agentDisplayFor is agentDisplayMap[key], or a plain entry labelled with the
// key for an external agent.
func agentDisplayFor(key string) agentDisplay {
	if d, ok := agentDisplayMap[key]; ok {
		return d
	}
	if name := externalAgentName(key); name != "" {
		return agentDisplay{Label: truncateDisplayWidth(name, maxExternalAgentLabelWidth, "…"), Color: palette.Muted, Char: externalAgentBarChar}
	}
	return agentDisplayMap[activityAgentUnknown]
}

var agentOrder = []string{
	activityAgentClaude, activityAgentCodex, activityAgentGemini, activityAgentAmp, activityAgentOpencode,
	activityAgentCopilot, activityAgentPi, activityAgentCursor, activityAgentDroid, activityAgentKiro,
	activityAgentAntigravity, activityAgentGoose, activityAgentUnknown,
}

// agentRenderOrder is the keys of counts in display order: built-in agents in
// agentOrder, then external agents by name, then Unknown.
func agentRenderOrder(counts map[string]int) []string {
	keys := make([]string, 0, len(counts))
	for _, id := range agentOrder {
		if id == activityAgentUnknown {
			break
		}
		if counts[id] > 0 {
			keys = append(keys, id)
		}
	}
	var external []string
	for id, count := range counts {
		if count > 0 && !slices.Contains(agentOrder, id) {
			external = append(external, id)
		}
	}
	slices.Sort(external)
	keys = append(keys, external...)
	if counts[activityAgentUnknown] > 0 {
		keys = append(keys, activityAgentUnknown)
	}
	return keys
}

// renderActivityHeader renders the stat cards, contribution heatmap, and repo
// chart — the sections common to both the sessions and commits views. The
// caller renders the recent-list section (sessions or commits) after it.
func renderActivityHeader(w io.Writer, sty activityStyles, stats contributionStats, repos []repoContribution, hourly []hourlyPoint) {
	fmt.Fprintln(w)
	renderStatCards(w, sty, stats)
	fmt.Fprintln(w)
	renderContributionChart(w, sty, hourly, repos)
	fmt.Fprintln(w)
	renderRepoChart(w, sty, repos)
	fmt.Fprintln(w)
}

func renderStatCards(w io.Writer, sty activityStyles, stats contributionStats) {
	cards := []struct {
		label string
		value string
		unit  string
		desc  string
	}{
		{"THROUGHPUT", fmt.Sprintf("%.1f", stats.Throughput), "k", "Avg. tokens/checkpoint"},
		{"ITERATION", fmt.Sprintf("%.1f", stats.Iteration), "x", "Avg sessions/checkpoint"},
		{"CONTINUITY", fmt.Sprintf("%.1f", stats.ContinuityH), "h", "Peak session length"},
		{"STREAK", strconv.Itoa(stats.Streak), " day", fmt.Sprintf("%d current", stats.CurrentStreak)},
	}

	cardWidth := (sty.width - 3) / 4 // 3 separators
	if cardWidth < 16 {
		cardWidth = 16
	}

	var topParts, midParts, botParts []string
	for _, c := range cards {
		lbl := padOrTruncate(c.label, cardWidth)
		dsc := padOrTruncate(c.desc, cardWidth)

		topParts = append(topParts, sty.render(sty.label, lbl))
		midParts = append(midParts, sty.render(sty.value, c.value)+sty.render(sty.unit, c.unit)+
			strings.Repeat(" ", max(0, cardWidth-len(c.value)-len(c.unit))))
		botParts = append(botParts, sty.render(sty.desc, dsc))
	}

	sep := sty.render(sty.dim, " │ ")
	fmt.Fprintln(w, strings.Join(topParts, sep))
	fmt.Fprintln(w, strings.Join(midParts, sep))
	fmt.Fprintln(w, strings.Join(botParts, sep))
}

func renderContributionChart(w io.Writer, sty activityStyles, hourly []hourlyPoint, repos []repoContribution) {
	renderDotChart(w, sty, hourly, repos)
}

func renderDotChart(w io.Writer, sty activityStyles, hourly []hourlyPoint, repos []repoContribution) {
	// Sum raw names before normalizing, so one agent spelled differently in
	// two repos is still one legend entry.
	rawTotals := make(map[string]int)
	total := 0
	for _, r := range repos {
		total += r.Total
		for agent, count := range r.Agents {
			rawTotals[agent] += count
		}
	}
	agentTotals := agentCounts(rawTotals)

	totalLabel := ""
	if total > 0 {
		totalLabel = sty.render(sty.muted, fmt.Sprintf("  %d checkpoints", total))
	}
	fmt.Fprintf(w, "%s%s\n", sty.render(sty.label, "CONTRIBUTIONS"), totalLabel)

	if len(hourly) == 0 {
		fmt.Fprintln(w, sty.render(sty.muted, "  No activity data"))
		return
	}

	now := time.Now().Local()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	numDays := 30

	// 4 hour bands: 0-5, 6-11, 12-17, 18-23
	type hourBand struct {
		label  string
		lo, hi int
	}
	bands := []hourBand{
		{" 0", 0, 5},
		{" 6", 6, 11},
		{"12", 12, 17},
		{"18", 18, 23},
	}

	// Grid: [band][day] -> best point
	type cell struct {
		value   int
		agentID string
	}
	grid := make([][]cell, len(bands))
	for i := range grid {
		grid[i] = make([]cell, numDays)
	}

	for _, p := range hourly {
		pt, err := time.ParseInLocation("2006-01-02", p.Date, time.Local)
		if err != nil {
			continue
		}
		dayIdx := int(today.Sub(pt).Hours() / 24)
		col := numDays - 1 - dayIdx
		if col < 0 || col >= numDays {
			continue
		}
		band := -1
		for i, hb := range bands {
			if p.Hour >= hb.lo && p.Hour <= hb.hi {
				band = i
				break
			}
		}
		if band < 0 {
			continue
		}
		if p.Value > grid[band][col].value {
			grid[band][col] = cell{value: p.Value, agentID: p.AgentID}
		}
	}

	sizeChars := []string{" ", "·", "•", "●", "⬤"}
	sizeFor := func(v int) int {
		switch {
		case v == 0:
			return 0
		case v <= 2:
			return 1
		case v <= 5:
			return 2
		case v <= 9:
			return 3
		default:
			return 4
		}
	}

	labelWidth := 3
	availCols := sty.width - labelWidth - 2
	colWidth := availCols / numDays
	if colWidth < 1 {
		colWidth = 1
	}

	// Date axis
	fmt.Fprint(w, strings.Repeat(" ", labelWidth+1))
	startDate := today.AddDate(0, 0, -(numDays - 1))
	lastMonth := ""
	for d := 0; d < numDays; d++ {
		date := startDate.AddDate(0, 0, d)
		month := date.Format("Jan")
		if month != lastMonth {
			fmt.Fprint(w, sty.render(sty.muted, month))
			labelCols := int(math.Ceil(float64(len(month)) / float64(max(colWidth, 1))))
			if labelCols < 1 {
				labelCols = 1
			}
			d += labelCols - 1
			lastMonth = month
		} else {
			fmt.Fprint(w, strings.Repeat(" ", colWidth))
		}
	}
	fmt.Fprintln(w)

	// Grid rows
	for band, hb := range bands {
		fmt.Fprint(w, sty.render(sty.dim, hb.label)+" ")
		for col := range numDays {
			c := grid[band][col]
			sz := sizeFor(c.value)
			if sz == 0 {
				fmt.Fprint(w, strings.Repeat(" ", colWidth))
			} else {
				fmt.Fprint(w, sty.renderAgent(c.agentID, sizeChars[sz])+strings.Repeat(" ", colWidth-1))
			}
		}
		fmt.Fprintln(w)
	}

	// Size legend
	fmt.Fprintln(w, sty.render(sty.dim, "     · 1-2   • 3-5   ● 6-9   ⬤ 10+"))

	// Agent legend
	if total > 0 {
		var parts []string
		for _, id := range agentRenderOrder(agentTotals) {
			pct := float64(agentTotals[id]) / float64(total) * 100
			display := agentDisplayFor(id)
			parts = append(parts, sty.renderAgent(id, fmt.Sprintf("● %s %d%%", display.Label, int(math.Round(pct)))))
		}
		fmt.Fprintln(w, strings.Join(parts, sty.render(sty.dim, "  ")))
	}
}

func renderRepoChart(w io.Writer, sty activityStyles, repos []repoContribution) {
	if len(repos) == 0 {
		return
	}

	fmt.Fprintln(w, sty.render(sty.label, "REPOSITORIES"))

	maxRepos := 5
	if len(repos) < maxRepos {
		maxRepos = len(repos)
	}
	display := repos[:maxRepos]

	maxCount := display[0].Total

	maxNameLen := 0
	for _, r := range display {
		if len(r.Repo) > maxNameLen {
			maxNameLen = len(r.Repo)
		}
	}
	if maxNameLen > 30 {
		maxNameLen = 30
	}

	countWidth := len(strconv.Itoa(maxCount))
	barWidth := sty.width - maxNameLen - countWidth - 4
	if barWidth < 10 {
		barWidth = 10
	}

	for _, r := range display {
		// padOrTruncate is rune-aware; truncating r.Repo with a byte slice
		// could split a multi-byte rune and emit invalid UTF-8.
		name := padOrTruncate(r.Repo, maxNameLen)

		bar := renderAgentBar(sty, r.Agents, maxCount, barWidth)
		count := fmt.Sprintf("%*d", countWidth, r.Total)

		fmt.Fprintf(w, "%s %s %s\n",
			sty.render(sty.repoNm, name),
			bar,
			sty.render(sty.muted, count))
	}
}

func renderAgentBar(sty activityStyles, agents map[string]int, maxCount, barWidth int) string {
	if maxCount == 0 {
		return strings.Repeat(" ", barWidth)
	}

	var b strings.Builder

	agents = agentCounts(agents)
	filled := 0
	for _, id := range agentRenderOrder(agents) {
		count := agents[id]
		segWidth := int(math.Round(float64(count) / float64(maxCount) * float64(barWidth)))
		if segWidth < 1 && count > 0 {
			segWidth = 1
		}
		if filled+segWidth > barWidth {
			segWidth = barWidth - filled
		}
		if segWidth <= 0 {
			continue
		}

		display := agentDisplayFor(id)
		seg := strings.Repeat(string(display.Char), segWidth)
		b.WriteString(sty.renderAgent(id, seg))
		filled += segWidth
	}

	if filled < barWidth {
		b.WriteString(sty.render(sty.dim, strings.Repeat("░", barWidth-filled)))
	}

	return b.String()
}

func renderCommitList(w io.Writer, sty activityStyles, days []commitDay) {
	renderCommitListN(w, sty, days, 3)
}

func renderCommitListN(w io.Writer, sty activityStyles, days []commitDay, maxDays int) {
	if len(days) == 0 {
		return
	}

	if maxDays <= 0 || maxDays > len(days) {
		maxDays = len(days)
	}

	for _, day := range days[:maxDays] {
		displayDate := formatCommitDate(day.Date)
		commitWord := "commits"
		if len(day.Commits) == 1 {
			commitWord = "commit"
		}

		fmt.Fprintf(w, "%s  %s\n",
			sty.render(sty.bold, displayDate),
			sty.render(sty.muted, fmt.Sprintf("%d %s", len(day.Commits), commitWord)))

		for _, c := range day.Commits {
			sha := c.CommitSHA
			if len(sha) > 7 {
				sha = sha[:7]
			}

			msg := "(no message)"
			if c.CommitMsg != nil && *c.CommitMsg != "" {
				msg = firstLine(*c.CommitMsg)
			}

			var badges []string
			for _, a := range uniqueCommitAgents(c) {
				badges = append(badges, sty.renderAgent(a, agentDisplayFor(a).Label))
			}

			fileStats := fmt.Sprintf("%d files", c.FilesChanged)
			if c.FilesChanged == 1 {
				fileStats = "1 file"
			}

			cpCount := len(c.Checkpoints)
			cpStr := ""
			if cpCount == 1 {
				cpStr = "1 checkpoint"
			} else if cpCount > 1 {
				cpStr = fmt.Sprintf("%d checkpoints", cpCount)
			}

			// Build right-aligned stats: +N / -N  M files  [K checkpoints]
			var statParts []string
			statParts = append(statParts,
				sty.render(sty.add, fmt.Sprintf("+%d", c.Additions))+
					sty.render(sty.muted, " / ")+
					sty.render(sty.del, fmt.Sprintf("-%d", c.Deletions)))
			statParts = append(statParts, sty.render(sty.muted, fileStats))
			if cpStr != "" {
				statParts = append(statParts, sty.render(sty.muted, cpStr))
			}
			rightSide := strings.Join(statParts, sty.render(sty.dim, "  "))
			// Plain length for padding (ANSI codes don't count)
			rightPlain := fmt.Sprintf("+%d / -%d  %s", c.Additions, c.Deletions, fileStats)
			if cpStr != "" {
				rightPlain += "  " + cpStr
			}

			// Build left side: hash  message  repo  [badges]
			left := sty.render(sty.commitH, sha) + " " +
				sty.render(sty.commitM, msg) + " " +
				sty.render(sty.muted, c.RepoFullName)
			leftPlain := sha + " " + msg + " " + c.RepoFullName
			var leftSb359 strings.Builder
			for _, badge := range badges {
				leftSb359.WriteString("  " + badge)
			}
			left += leftSb359.String()
			var leftPlainSb362 strings.Builder
			for _, a := range uniqueCommitAgents(c) {
				leftPlainSb362.WriteString("  " + agentDisplayFor(a).Label)
			}
			leftPlain += leftPlainSb362.String()

			// Truncate message if line would exceed width
			maxMsg := sty.width - (lipgloss.Width(leftPlain) - lipgloss.Width(msg)) - lipgloss.Width(rightPlain) - 2
			if maxMsg < 10 {
				maxMsg = 10
			}
			if lipgloss.Width(msg) > maxMsg {
				msg = truncateDisplayWidth(msg, maxMsg, "...")
				// Rebuild left side with truncated message
				left = sty.render(sty.commitH, sha) + " " +
					sty.render(sty.commitM, msg) + " " +
					sty.render(sty.muted, c.RepoFullName)
				leftPlain = sha + " " + msg + " " + c.RepoFullName
				var leftSb378 strings.Builder
				for _, badge := range badges {
					leftSb378.WriteString("  " + badge)
				}
				left += leftSb378.String()
				var leftPlainSb381 strings.Builder
				for _, a := range uniqueCommitAgents(c) {
					leftPlainSb381.WriteString("  " + agentDisplayFor(a).Label)
				}
				leftPlain += leftPlainSb381.String()
			}

			gap := sty.width - lipgloss.Width(leftPlain) - lipgloss.Width(rightPlain)
			if gap < 2 {
				gap = 2
			}
			fmt.Fprintf(w, "%s%s%s\n", left, strings.Repeat(" ", gap), rightSide)
		}
		fmt.Fprintln(w)
	}
}

// sessionTitleMaxRunes caps the display-name *content* at 120 runes, matching
// entire.io's Overview row (`displayName.slice(0, 120) + "…"`): the ellipsis is
// appended as an overflow marker on top of the 120, so the rendered title can
// be 121 runes — this is a content cap, not a hard total-length cap. On a real
// terminal the width-based truncation below usually shortens it further first.
const sessionTitleMaxRunes = 120

func renderSessionList(w io.Writer, sty activityStyles, days []sessionDay) {
	renderSessionListN(w, sty, days, 3)
}

// renderSessionListN renders the recent-session feed grouped by day (newest
// first), mirroring the entire.io Overview list: a per-day header with a
// session count, then one row per session. maxDays <= 0 renders every day.
func renderSessionListN(w io.Writer, sty activityStyles, days []sessionDay, maxDays int) {
	if len(days) == 0 {
		return
	}
	if maxDays <= 0 || maxDays > len(days) {
		maxDays = len(days)
	}

	for _, day := range days[:maxDays] {
		displayDate := formatCommitDate(day.Date)
		sessionWord := nounSessions
		if len(day.Sessions) == 1 {
			sessionWord = strings.TrimSuffix(sessionWord, "s")
		}

		fmt.Fprintf(w, "%s  %s\n",
			sty.render(sty.bold, displayDate),
			sty.render(sty.muted, fmt.Sprintf("%d %s", len(day.Sessions), sessionWord)))

		for _, s := range day.Sessions {
			renderSessionRow(w, sty, s)
		}
		fmt.Fprintln(w)
	}
}

// renderSessionRow renders one session: title  repo  [public]  agent  …  model  checkpoints.
// Left side is the session's display name, repo, an optional public tag, and
// the agent badge; right side (right-aligned) is the friendly model label and
// checkpoint count. Fields mirror the entire.io Overview row.
func renderSessionRow(w io.Writer, sty activityStyles, s userSession) {
	agentID := agentUnknown
	if s.Agent != nil {
		agentID = agentKey(*s.Agent)
	}
	agentLabel := agentDisplayFor(agentID).Label

	title := strings.TrimSpace(s.DisplayName)
	if title == "" {
		title = "(untitled session)"
	}
	if runes := []rune(title); len(runes) > sessionTitleMaxRunes {
		title = string(runes[:sessionTitleMaxRunes]) + "…"
	}

	model := ""
	if s.Model != nil {
		model = formatModel(*s.Model)
	}

	cpStr := fmt.Sprintf("%d checkpoints", s.CheckpointCount)
	if s.CheckpointCount == 1 {
		cpStr = "1 checkpoint"
	}

	// Right side: [model  ]checkpoints, right-aligned.
	rightSide := sty.render(sty.muted, cpStr)
	rightPlain := cpStr
	if model != "" {
		rightSide = sty.render(sty.muted, model) + sty.render(sty.dim, "  ") + rightSide
		rightPlain = model + "  " + cpStr
	}

	// Public tag (rare from the entire-api cell, which reports isPublic=false).
	publicRendered, publicPlain := "", ""
	if s.IsPublic {
		publicRendered = "  " + sty.render(sty.add, "public")
		publicPlain = "  public"
	}

	buildLeft := func(t string) (rendered, plain string) {
		rendered = sty.render(sty.commitM, t) + " " +
			sty.render(sty.muted, s.RepoFullName) + publicRendered +
			"  " + sty.renderAgent(agentID, agentLabel)
		plain = t + " " + s.RepoFullName + publicPlain + "  " + agentLabel
		return rendered, plain
	}
	left, leftPlain := buildLeft(title)

	// Truncate the title if the row would exceed the terminal width.
	maxTitle := sty.width - (lipgloss.Width(leftPlain) - lipgloss.Width(title)) - lipgloss.Width(rightPlain) - 2
	if maxTitle < 10 {
		maxTitle = 10
	}
	if lipgloss.Width(title) > maxTitle {
		title = truncateDisplayWidth(title, maxTitle, "…")
		left, leftPlain = buildLeft(title)
	}

	gap := sty.width - lipgloss.Width(leftPlain) - lipgloss.Width(rightPlain)
	if gap < 2 {
		gap = 2
	}
	fmt.Fprintf(w, "%s%s%s\n", left, strings.Repeat(" ", gap), rightSide)
}

func uniqueCommitAgents(c userCommit) []string {
	seen := make(map[string]int)
	for _, cp := range c.Checkpoints {
		agents := cp.Agents
		// Fall back to singular Agent field when Agents slice is empty
		if len(agents) == 0 && cp.Agent != "" {
			agents = []string{cp.Agent}
		}
		for _, a := range agents {
			seen[agentKey(a)]++
		}
	}
	merged := mergeCaseVariants(seen)
	result := make([]string, 0, len(merged))
	for id := range merged {
		result = append(result, id)
	}
	sort.Strings(result)
	return result
}

func formatCommitDate(dateStr string) string {
	return formatCommitDateAt(dateStr, time.Now(), time.Local)
}

func formatCommitDateAt(dateStr string, now time.Time, loc *time.Location) string {
	t, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		return dateStr
	}
	now = now.In(loc)
	// Represent calendar dates in UTC: local days can span 23 or 25 hours,
	// and DST can even skip local midnight.
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch {
	case t.Equal(today):
		return t.Format("Monday 2 Jan") + " (today)"
	case t.Equal(today.AddDate(0, 0, -1)):
		return t.Format("Monday 2 Jan") + " (yesterday)"
	default:
		return t.Format("Monday 2 Jan")
	}
}

func padOrTruncate(s string, width int) string {
	runes := []rune(s)
	if len(runes) > width {
		return string(runes[:width-1]) + "…"
	}
	return s + strings.Repeat(" ", width-len(runes))
}

func truncateDisplayWidth(s string, width int, tail string) string {
	if lipgloss.Width(s) <= width {
		return s
	}
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(tail) >= width {
		return tail[:width]
	}

	var b strings.Builder
	remaining := width - lipgloss.Width(tail)
	for _, r := range s {
		if lipgloss.Width(b.String()+string(r)) > remaining {
			break
		}
		b.WriteRune(r)
	}
	return b.String() + tail
}
