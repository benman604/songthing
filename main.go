package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/joho/godotenv"
)

const offsetStep = 0.1 // seconds per shift
const defaultBPM = 120 // fallback beats per minute

type lyricLine struct {
	Time float64 `json:"time"`
	Text string  `json:"text"`
}

// cachedSong represents the cached metadata and lyrics for a song
type cachedSong struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Artist       string      `json:"artist"`
	Duration     float64     `json:"duration"`
	Tempo        int         `json:"tempo"`
	SyncedLyrics string      `json:"syncedLyrics"`
	Lyrics       []lyricLine `json:"lyrics"`
	CachedAt     time.Time   `json:"cachedAt"`
}

const cacheDir = "cache"

// generateSongID creates a unique ID for a song based on artist and track name
func generateSongID(artist, track string) string {
	key := strings.ToLower(strings.TrimSpace(artist)) + "|" + strings.ToLower(strings.TrimSpace(track))
	hash := sha256.Sum256([]byte(key))
	return hex.EncodeToString(hash[:8]) // Use first 8 bytes for shorter ID
}

// getCachePath returns the path to the cache file for a song
func getCachePath(songID string) string {
	execPath, err := os.Executable()
	if err != nil {
		return filepath.Join(cacheDir, songID+".json")
	}
	return filepath.Join(filepath.Dir(execPath), cacheDir, songID+".json")
}

// getCacheDir returns the cache directory path
func getCacheDir() string {
	execPath, err := os.Executable()
	if err != nil {
		return cacheDir
	}
	return filepath.Join(filepath.Dir(execPath), cacheDir)
}

// loadFromCache attempts to load lyrics from cache
func loadFromCache(artist, track string) (*cachedSong, error) {
	songID := generateSongID(artist, track)
	cachePath := getCachePath(songID)

	data, err := os.ReadFile(cachePath)
	if err != nil {
		return nil, err
	}

	var cached cachedSong
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, err
	}

	return &cached, nil
}

// saveToCache saves lyrics and tempo to cache
func saveToCache(artist, track string, duration float64, tempo int, syncedLyrics string, lyrics []lyricLine) error {
	songID := generateSongID(artist, track)
	cacheDirectory := getCacheDir()

	// Ensure cache directory exists
	if err := os.MkdirAll(cacheDirectory, 0755); err != nil {
		return err
	}

	cached := cachedSong{
		ID:           songID,
		Name:         track,
		Artist:       artist,
		Duration:     duration,
		Tempo:        tempo,
		SyncedLyrics: syncedLyrics,
		Lyrics:       lyrics,
		CachedAt:     time.Now(),
	}

	data, err := json.MarshalIndent(cached, "", "  ")
	if err != nil {
		return err
	}

	cachePath := getCachePath(songID)
	return os.WriteFile(cachePath, data, 0644)
}

type model struct {
	position     float64 // internal timer
	track        string
	artist       string
	playing      bool      // internal state
	lastTick     time.Time // when we last updated position
	lyrics       []lyricLine
	loading      bool
	width        int
	height       int
	score        int
	totalHits    int
	status       string
	statusTime   time.Time
	duration     float64
	bpm          int              // beats per minute
	wordIndex    int              // current word index in current lyric
	lyricIndex   int              // current lyric line index
	wordHits     []bool           // track hits for current lyric line
	wordBuffers  []string         // typed content for each word (word mode)
	offset       float64          // lyrics timing offset (positive = lyrics earlier)
	lineScores   map[int]int      // score percentage per lyric line
	lineTotals   map[int]int      // total words per lyric line
	lineWordHits map[int][]bool   // word hits per line for rendering past lines
	lineWordBufs map[int][]string // typed buffers per line for word mode rendering
	charMode     bool             // true = first char only, false = full word mode
	charIndex    int              // current char index within word (for full word mode)
	charBuffer   string           // typed characters for current word (for full word mode)
}

type tickMsg time.Time
type spotifyMsg struct {
	position float64
	track    string
	artist   string
	playing  bool
	duration float64
}
type lyricsMsg struct {
	lyrics   []lyricLine
	duration float64
	tempo    int
}

func pollSpotify() tea.Msg {
	pos := runOsascript(`tell application "Spotify" to player position`)
	track := runOsascript(`tell application "Spotify" to name of current track`)
	artist := runOsascript(`tell application "Spotify" to artist of current track`)
	state := runOsascript(`tell application "Spotify" to player state as string`)
	duration := runOsascript(`tell application "Spotify" to duration of current track`)

	posFloat, _ := strconv.ParseFloat(strings.TrimSpace(pos), 64)
	durFloat, _ := strconv.ParseFloat(strings.TrimSpace(duration), 64)
	return spotifyMsg{
		position: posFloat,
		track:    strings.TrimSpace(track),
		artist:   strings.TrimSpace(artist),
		playing:  strings.TrimSpace(state) == "playing",
		duration: durFloat / 1000, // Spotify returns ms
	}
}

func fetchLyrics(artist, track string) tea.Cmd {
	return func() tea.Msg {
		// Check cache first
		if cached, err := loadFromCache(artist, track); err == nil && cached != nil {
			tempo := cached.Tempo
			if tempo == 0 {
				tempo = defaultBPM
			}
			return lyricsMsg{lyrics: cached.Lyrics, duration: cached.Duration, tempo: tempo}
		}

		// Fetch lyrics from lrclib API
		apiURL := fmt.Sprintf("https://lrclib.net/api/get?artist_name=%s&track_name=%s",
			url.QueryEscape(artist), url.QueryEscape(track))

		resp, err := http.Get(apiURL)
		if err != nil {
			return lyricsMsg{lyrics: nil, tempo: defaultBPM}
		}
		defer resp.Body.Close()

		var result struct {
			SyncedLyrics string  `json:"syncedLyrics"`
			Duration     float64 `json:"duration"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return lyricsMsg{lyrics: nil, tempo: defaultBPM}
		}

		lyrics := parseLRC(result.SyncedLyrics)

		// Fetch tempo from RapidAPI
		tempo := fetchTempo(artist, track)

		// Save to cache
		if len(lyrics) > 0 {
			_ = saveToCache(artist, track, result.Duration, tempo, result.SyncedLyrics, lyrics)
		}

		return lyricsMsg{lyrics: lyrics, duration: result.Duration, tempo: tempo}
	}
}

// fetchTempo fetches the tempo/BPM for a song from RapidAPI
func fetchTempo(artist, track string) int {
	apiURL := fmt.Sprintf("https://track-analysis.p.rapidapi.com/pktx/analysis?song=%s&artist=%s",
		url.QueryEscape(track), url.QueryEscape(artist))

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return defaultBPM
	}

	apiKey := os.Getenv("RAPIDAPI_KEY")
	if apiKey == "" {
		return defaultBPM
	}

	req.Header.Add("x-rapidapi-key", apiKey)
	req.Header.Add("x-rapidapi-host", "track-analysis.p.rapidapi.com")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return defaultBPM
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return defaultBPM
	}

	var result struct {
		Tempo int `json:"tempo"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return defaultBPM
	}

	if result.Tempo > 0 {
		return result.Tempo
	}
	return defaultBPM
}

func parseLRC(lrc string) []lyricLine {
	var lyrics []lyricLine
	re := regexp.MustCompile(`\[(\d+):(\d+)\.(\d+)\]\s*(.*)`)

	for _, line := range strings.Split(lrc, "\n") {
		matches := re.FindStringSubmatch(line)
		if len(matches) == 5 {
			mins, _ := strconv.Atoi(matches[1])
			secs, _ := strconv.Atoi(matches[2])
			ms, _ := strconv.Atoi(matches[3])
			// Handle both .xx and .xxx formats
			if len(matches[3]) == 2 {
				ms *= 10
			}
			t := float64(mins)*60 + float64(secs) + float64(ms)/1000
			lyrics = append(lyrics, lyricLine{Time: t, Text: matches[4]})
		}
	}
	return lyrics
}

func runOsascript(script string) string {
	out, _ := exec.Command("osascript", "-e", script).Output()
	return string(out)
}

func (m model) Init() tea.Cmd {
	return tea.Batch(pollSpotify, tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(50*time.Millisecond, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (m model) currentLyricIndex() int {
	if len(m.lyrics) == 0 {
		return -1
	}
	adjustedPos := m.position + m.offset
	idx := -1
	for i, l := range m.lyrics {
		if l.Time <= adjustedPos {
			idx = i
		} else {
			break
		}
	}
	return idx
}

func (m model) currentLyric() string {
	idx := m.currentLyricIndex()
	if idx < 0 {
		return ""
	}
	return m.lyrics[idx].Text
}

func (m *model) syncLyricIndex() {
	newIdx := m.currentLyricIndex()
	if newIdx != m.lyricIndex {
		// Save score for the line we're leaving
		if m.lyricIndex >= 0 {
			words := m.getWordsForLine(m.lyricIndex)
			typableWords := 0
			for _, w := range words {
				if hasAlphanumeric(w) {
					typableWords++
				}
			}

			// Count missed words (words not typed)
			missedWords := typableWords - len(m.wordHits)
			if missedWords > 0 {
				m.totalHits += missedWords
			}

			// Calculate and store line score
			if typableWords > 0 {
				hits := 0
				for _, h := range m.wordHits {
					if h {
						hits++
					}
				}
				scorePercent := (hits * 100) / typableWords
				m.lineScores[m.lyricIndex] = scorePercent
				m.lineTotals[m.lyricIndex] = typableWords

				// Set end-of-line status
				// MISSED! takes priority if any words were not typed
				if missedWords > 0 {
					m.status = "MISSED!"
				} else if scorePercent == 100 {
					m.status = "PERFECT!"
				} else if scorePercent >= 80 {
					m.status = "GOOD!"
				} else if scorePercent >= 50 {
					m.status = "OK!"
				} else {
					m.status = "HORRIBLE!"
				}
				m.statusTime = time.Now()
			}

			// Store word hits for this line so we can render it later
			if m.lineWordHits == nil {
				m.lineWordHits = make(map[int][]bool)
			}
			m.lineWordHits[m.lyricIndex] = append([]bool{}, m.wordHits...)

			// Store word buffers for word mode rendering
			if m.lineWordBufs == nil {
				m.lineWordBufs = make(map[int][]string)
			}
			m.lineWordBufs[m.lyricIndex] = append([]string{}, m.wordBuffers...)
		}

		m.lyricIndex = newIdx
		m.wordIndex = 0
		m.wordHits = nil
		m.wordBuffers = nil
		m.charIndex = 0
		m.charBuffer = ""

		// Skip initial non-alphanumeric words
		if newIdx >= 0 {
			words := m.getWordsForLine(newIdx)
			for m.wordIndex < len(words) && !hasAlphanumeric(words[m.wordIndex]) {
				m.wordIndex++
			}
		}
	}
}

func (m model) getWordsForLine(idx int) []string {
	if idx < 0 || idx >= len(m.lyrics) {
		return nil
	}
	return strings.Fields(m.lyrics[idx].Text)
}

func (m model) currentWords() []string {
	lyric := m.currentLyric()
	if lyric == "" {
		return nil
	}
	return strings.Fields(lyric)
}

// getFirstAlphanumeric returns the index of first alphanumeric char, or -1 if none
func getFirstAlphanumeric(word string) int {
	for i, r := range word {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return i
		}
	}
	return -1
}

// getTargetChar returns the lowercase target character for a word (first alphanumeric)
func getTargetChar(word string) string {
	idx := getFirstAlphanumeric(word)
	if idx < 0 {
		return ""
	}
	return strings.ToLower(string(word[idx]))
}

// hasAlphanumeric checks if word has any alphanumeric character
func hasAlphanumeric(word string) bool {
	return getFirstAlphanumeric(word) >= 0
}

// getAlphanumerics returns all alphanumeric characters from a word
func getAlphanumerics(word string) string {
	var result strings.Builder
	for _, r := range word {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			result.WriteRune(r)
		}
	}
	return result.String()
}

// renderCharModeMiss renders a word with first alphanumeric char in red, rest dim
func renderCharModeMiss(word string, dimStyle, errorStyle lipgloss.Style) string {
	alphaIdx := getFirstAlphanumeric(word)
	if alphaIdx >= 0 && alphaIdx < len(word) {
		before := word[:alphaIdx]
		target := string(word[alphaIdx])
		after := ""
		if alphaIdx+1 < len(word) {
			after = word[alphaIdx+1:]
		}
		return dimStyle.Render(before) + errorStyle.Render(target) + dimStyle.Render(after)
	}
	return dimStyle.Render(word)
}

// renderWordModeMiss renders a word with typed chars colored (green=correct, red=wrong) and untyped chars gray
func renderWordModeMiss(word, typedBuf string, dimStyle, errorStyle, successStyle lipgloss.Style) string {
	var wordParts strings.Builder
	alphaCount := 0
	for _, r := range word {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if alphaCount < len(typedBuf) {
				// Was typed - check if correct
				if strings.EqualFold(string(typedBuf[alphaCount]), string(r)) {
					wordParts.WriteString(successStyle.Render(string(r)))
				} else {
					wordParts.WriteString(errorStyle.Render(string(r)))
				}
			} else {
				// Not typed (incomplete) - gray
				wordParts.WriteString(dimStyle.Render(string(r)))
			}
			alphaCount++
		} else {
			// Non-alphanumeric - dim
			wordParts.WriteString(dimStyle.Render(string(r)))
		}
	}
	return wordParts.String()
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		case "Q":
			return m, tea.Quit
		case "P":
			if m.playing {
				runOsascript(`tell application "Spotify" to pause`)
				m.playing = false
			} else {
				runOsascript(`tell application "Spotify" to play`)
				m.playing = true
			}
			return m, nil
		case "R":
			runOsascript(`tell application "Spotify" to set player position to 0`)
			m.position = 0
			m.score = 0
			m.totalHits = 0
			m.wordIndex = 0
			m.lyricIndex = -1
			m.wordHits = nil
			m.wordBuffers = nil
			m.charIndex = 0
			m.charBuffer = ""
			m.lineScores = make(map[int]int)
			m.lineTotals = make(map[int]int)
			m.lineWordHits = make(map[int][]bool)
			m.lineWordBufs = make(map[int][]string)
			m.lastTick = time.Now()
			return m, nil
		case "<", ",":
			// Shift lyrics earlier (increase offset)
			m.offset += offsetStep
			m.status = fmt.Sprintf("offset: %+.1fs", m.offset)
			m.statusTime = time.Now()
			return m, nil
		case ">", ".":
			// Shift lyrics later (decrease offset)
			m.offset -= offsetStep
			m.status = fmt.Sprintf("offset: %+.1fs", m.offset)
			m.statusTime = time.Now()
			return m, nil
		case "M":
			// Toggle between Char and Word mode
			m.charMode = !m.charMode
			m.charIndex = 0
			m.charBuffer = ""
			if m.charMode {
				m.status = "Mode: Char"
			} else {
				m.status = "Mode: Word"
			}
			m.statusTime = time.Now()
			return m, nil
		case "backspace":
			// In word mode, allow backspace within current word
			if !m.charMode && len(m.charBuffer) > 0 {
				m.charBuffer = m.charBuffer[:len(m.charBuffer)-1]
				m.charIndex--
			}
			return m, nil
		case " ":
			// Space in word mode completes the word
			if !m.charMode && m.playing {
				words := m.currentWords()
				if len(words) > 0 && m.wordIndex < len(words) {
					currentWord := words[m.wordIndex]
					targetAlphas := getAlphanumerics(currentWord)

					// Check if typed matches target
					hit := strings.EqualFold(m.charBuffer, targetAlphas)

					m.wordHits = append(m.wordHits, hit)
					m.wordBuffers = append(m.wordBuffers, m.charBuffer)
					m.totalHits++
					if hit {
						m.score++
					} else {
						m.status = "MISS!"
						m.statusTime = time.Now()
					}
					m.wordIndex++
					m.charIndex = 0
					m.charBuffer = ""

					// Skip any following words that have no alphanumeric
					for m.wordIndex < len(words) && !hasAlphanumeric(words[m.wordIndex]) {
						m.wordIndex++
					}
				}
			}
			return m, nil
		default:
			// Game input
			if m.playing && len(msg.String()) == 1 {
				words := m.currentWords()
				if len(words) > 0 && m.wordIndex < len(words) {
					currentWord := words[m.wordIndex]

					if m.charMode {
						// First char mode - original behavior
						targetChar := getTargetChar(currentWord)

						if targetChar == "" {
							return m, nil
						}

						hit := strings.ToLower(msg.String()) == targetChar

						m.wordHits = append(m.wordHits, hit)
						m.totalHits++
						if hit {
							m.score++
						} else {
							m.status = "MISS!"
							m.statusTime = time.Now()
						}
						m.wordIndex++

						// Skip any following words that have no alphanumeric
						for m.wordIndex < len(words) && !hasAlphanumeric(words[m.wordIndex]) {
							m.wordIndex++
						}
					} else {
						// Full word mode - type each character
						m.charBuffer += msg.String()
						m.charIndex++

						// Auto-space on last word when fully typed
						targetAlphas := getAlphanumerics(currentWord)
						isLastTypableWord := true
						for j := m.wordIndex + 1; j < len(words); j++ {
							if hasAlphanumeric(words[j]) {
								isLastTypableWord = false
								break
							}
						}
						if isLastTypableWord && len(m.charBuffer) >= len(targetAlphas) {
							// Auto-complete last word
							hit := strings.EqualFold(m.charBuffer, targetAlphas)
							m.wordHits = append(m.wordHits, hit)
							m.wordBuffers = append(m.wordBuffers, m.charBuffer)
							m.totalHits++
							if hit {
								m.score++
							} else {
								m.status = "MISS!"
								m.statusTime = time.Now()
							}
							m.wordIndex++
							m.charIndex = 0
							m.charBuffer = ""
						}
					}
				}
			}
			return m, nil
		}

	case tickMsg:
		now := time.Time(msg)
		if m.playing {
			m.position += now.Sub(m.lastTick).Seconds()
			m.syncLyricIndex()
		}
		m.lastTick = now
		// Clear status after 500ms
		if m.status != "" && time.Since(m.statusTime) > 500*time.Millisecond {
			m.status = ""
		}
		return m, tickCmd()

	case spotifyMsg:
		oldTrack := m.track
		m.position = msg.position
		m.track = msg.track
		m.artist = msg.artist
		m.playing = msg.playing
		m.lastTick = time.Now()
		if msg.duration > 0 {
			m.duration = msg.duration
		}

		var cmds []tea.Cmd
		// Fetch lyrics if track changed or first load
		if oldTrack != m.track && m.track != "" {
			m.loading = true
			m.lyrics = nil
			m.score = 0
			m.totalHits = 0
			m.wordIndex = 0
			m.lyricIndex = -1
			m.wordHits = nil
			m.lineScores = make(map[int]int)
			m.lineTotals = make(map[int]int)
			m.lineWordHits = make(map[int][]bool)
			cmds = append(cmds, fetchLyrics(m.artist, m.track))
		}
		// Schedule next poll in 2 seconds
		cmds = append(cmds, tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
			return pollSpotify()
		}))
		return m, tea.Batch(cmds...)

	case lyricsMsg:
		m.loading = false
		m.lyrics = msg.lyrics
		if msg.duration > 0 {
			m.duration = msg.duration
		}
		if msg.tempo > 0 {
			m.bpm = msg.tempo
		} else {
			m.bpm = defaultBPM
		}
		return m, nil
	}
	return m, nil
}

func (m model) View() string {
	if m.width == 0 {
		m.width = 80
	}
	if m.height == 0 {
		m.height = 24
	}

	if m.loading {
		loadingStyle := lipgloss.NewStyle().
			Width(m.width).
			Height(m.height).
			Align(lipgloss.Center, lipgloss.Center)
		return loadingStyle.Render("Loading lyrics...")
	}

	// Styles
	dimStyle := lipgloss.NewStyle().Faint(true)
	highlightStyle := lipgloss.NewStyle().Bold(true).Background(lipgloss.Color("11")).Foreground(lipgloss.Color("16")) // yellow
	errorStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("9"))                                                  // red
	successStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("10"))                                               // green
	yellowStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("11"))                                                // yellow for 50-80%
	whiteStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("15"))                                                 // white

	// Top bar with animated arrows
	mins := int(m.position) / 60
	secs := int(m.position) % 60
	timeSig := fmt.Sprintf("%02d:%02d", mins, secs)

	status := "▶"
	if !m.playing {
		status = "⏸"
	}
	titlePart := fmt.Sprintf("%s %s - %s ", status, m.track, m.artist)

	scorePercent := 0
	if m.totalHits > 0 {
		scorePercent = (m.score * 100) / m.totalHits
	}
	progPercent := 0
	if m.duration > 0 {
		progPercent = int((m.position / m.duration) * 100)
		if progPercent > 100 {
			progPercent = 100
		}
	}
	rightStats := fmt.Sprintf(" %d%% | score:%d%% | %s", progPercent, scorePercent, timeSig)

	// Calculate arrow section width
	titleWidth := lipgloss.Width(titlePart)
	statsWidth := lipgloss.Width(rightStats)
	arrowSpace := m.width - titleWidth - statsWidth
	if arrowSpace < 0 {
		arrowSpace = 0
	}

	// Build progress bar with asterisks
	var arrowSection string
	if arrowSpace > 0 {
		// Calculate how many asterisk positions to fill based on progress
		filledEnd := (progPercent * arrowSpace) / 100

		// Build progress pattern: "* * * *" style (asterisk every 2 chars)
		var progress strings.Builder
		for i := 0; i < arrowSpace; i++ {
			if i < filledEnd && i%2 == 0 {
				progress.WriteString("*")
			} else {
				progress.WriteString(" ")
			}
		}
		arrowSection = dimStyle.Render(progress.String())
	} else {
		arrowSection = ""
	}

	topBar := titlePart + arrowSection + rightStats

	// Pillar layout dimensions
	pillarWidth := 3                         // gap between sides
	halfWidth := (m.width - pillarWidth) / 2 // each side gets half
	contentHeight := m.height - 2            // 1 for top bar, 1 for bottom bar
	centerLine := contentHeight / 2          // vertical center for current lyric

	currentIdx := m.currentLyricIndex()

	// Build left side (ONLY past lyrics with scores, center row = indicator only)
	var leftLines []string
	for row := 0; row < contentHeight; row++ {
		lyricOffset := row - centerLine // negative = past, 0 = current, positive = future

		var lineStr string
		if lyricOffset == -1 {
			// Gap line above center - empty
			lineStr = ""
		} else if lyricOffset == 0 {
			// Center row - show indicator or beat arrow
			if m.status != "" {
				switch m.status {
				case "PERFECT!", "GOOD!":
					lineStr = successStyle.Render("[" + m.status + "]")
				case "OK!":
					lineStr = yellowStyle.Render("[" + m.status + "]")
				default: // MISS!, MISSED!, HORRIBLE!
					lineStr = errorStyle.Render("[" + m.status + "]")
				}
			} else if m.playing {
				// Beat sync
				bpm := m.bpm
				if bpm == 0 {
					bpm = defaultBPM
				}
				beatDuration := 60.0 / float64(bpm)
				beatNumber := m.position / beatDuration
				beatPhase := beatNumber - float64(int(beatNumber))

				// Dancing emoticon at half BPM
				halfBeatNum := int(beatNumber)
				dancers := []string{
					"♪(ง ˙˘˙ )ว♫  ",
					"♫(ว ˙˘˙ )ง♪  ",
				}
				dancer := dancers[halfBeatNum%2]

				// Shifting arrows
				arrowFrames := []string{
					">  >  >  >",
					" >  >  >  ",
					"  >  >  > ",
					">  >  >  >",
					" >  >  >  ",
					"  >  >  > ",
				}

				arrowIdx := int(beatNumber) % len(arrowFrames)

				// Pulse on beat
				if beatPhase < 0.15 {
					lineStr = dancer + arrowFrames[arrowIdx]
				} else {
					lineStr = dimStyle.Render(dancer + arrowFrames[arrowIdx])
				}
			}
		} else if lyricOffset < -1 {
			// Past line - show with colored words and score
			// Shift index up by 1 so immediate previous line appears above the gap
			lyricIdx := currentIdx + lyricOffset + 1
			if lyricIdx >= 0 && lyricIdx < len(m.lyrics) {
				coloredText := m.renderPastLine(lyricIdx, dimStyle, errorStyle, whiteStyle)
				if coloredText == "" {
					coloredText = dimStyle.Render("♪")
				}
				scoreStr := ""
				if score, ok := m.lineScores[lyricIdx]; ok {
					scoreStr = fmt.Sprintf(" %d%%", score)
					if score < 50 {
						scoreStr = errorStyle.Render(scoreStr)
					} else if score < 80 {
						scoreStr = yellowStyle.Render(scoreStr)
					} else {
						scoreStr = successStyle.Render(scoreStr)
					}
				}
				lineStr = coloredText + scoreStr
			}
		}
		// Future lines (lyricOffset > 0) - leave empty on left side

		// Right-align to half width
		lineWidth := lipgloss.Width(lineStr)
		if lineWidth < halfWidth {
			lineStr = strings.Repeat(" ", halfWidth-lineWidth) + lineStr
		} else if lineWidth > halfWidth {
			// Truncate from left if too long
			lineStr = lineStr[lineWidth-halfWidth:]
		}
		leftLines = append(leftLines, lineStr)
	}

	// Build right side (ONLY current line and future, left-aligned)
	var rightLines []string
	for row := 0; row < contentHeight; row++ {
		lyricOffset := row - centerLine
		lyricIdx := currentIdx + lyricOffset

		var lineStr string
		if lyricOffset == -1 {
			// Gap line above center - empty
			lineStr = ""
		} else if lyricOffset == 0 && lyricIdx >= 0 && lyricIdx < len(m.lyrics) {
			// Current line - render with word highlighting
			gameContent := m.renderLyricStyled(dimStyle, highlightStyle, errorStyle, successStyle)
			if gameContent == "" {
				gameContent = dimStyle.Render("♪ ♪ ♪")
			}
			lineStr = gameContent
		} else if lyricOffset > 0 && lyricIdx >= 0 && lyricIdx < len(m.lyrics) {
			// Future line - dim
			text := m.lyrics[lyricIdx].Text
			if text == "" {
				text = "♪"
			}
			lineStr = dimStyle.Render(text)
		}
		// Past lines (lyricOffset < 0) - leave empty on right side

		rightLines = append(rightLines, lineStr)
	}

	// Combine left and right with pillar gap
	var mainLines []string
	pillarGap := strings.Repeat(" ", pillarWidth)
	for i := 0; i < contentHeight; i++ {
		left := ""
		right := ""
		if i < len(leftLines) {
			left = leftLines[i]
		}
		if i < len(rightLines) {
			right = rightLines[i]
		}
		mainLines = append(mainLines, left+pillarGap+right)
	}
	mainContent := strings.Join(mainLines, "\n")

	// Bottom bar
	playPauseKey := "[P]=play"
	if m.playing {
		playPauseKey = "[P]=pause"
	}
	modeStr := "Word"
	if m.charMode {
		modeStr = "Char"
	}
	leftControls := fmt.Sprintf("%s [R] [Q] [M]=%s", playPauseKey, modeStr)
	offsetStr := fmt.Sprintf("%+.1fs", m.offset)
	rightControls := fmt.Sprintf("[<][>]=shift %s", offsetStr)

	// Calculate padding between left and right controls
	padding := m.width - lipgloss.Width(leftControls) - lipgloss.Width(rightControls)
	if padding < 1 {
		padding = 1
	}
	bottomBar := leftControls + strings.Repeat(" ", padding) + rightControls

	// Combine all sections
	return lipgloss.JoinVertical(lipgloss.Left, topBar, mainContent, bottomBar)
}

func (m model) renderLyricStyled(dimStyle, highlightStyle, errorStyle, successStyle lipgloss.Style) string {
	words := m.currentWords()
	if len(words) == 0 {
		return ""
	}

	futureStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8")) // gray

	var parts []string
	for i, word := range words {
		alphaIdx := getFirstAlphanumeric(word)

		if i < m.wordIndex {
			// Already typed
			if i < len(m.wordHits) && m.wordHits[i] {
				// Hit - whole word green
				parts = append(parts, successStyle.Render(word))
			} else if i < len(m.wordHits) {
				// Miss - check mode for rendering
				if m.charMode || i >= len(m.wordBuffers) {
					parts = append(parts, renderCharModeMiss(word, dimStyle, errorStyle))
				} else {
					parts = append(parts, renderWordModeMiss(word, m.wordBuffers[i], dimStyle, errorStyle, successStyle))
				}
			} else {
				// Skipped (no alphanumeric) - dim
				parts = append(parts, dimStyle.Render(word))
			}
		} else if i == m.wordIndex {
			// Current word
			if m.charMode {
				// Char mode - highlight first alphanumeric char in yellow
				if alphaIdx >= 0 && alphaIdx < len(word) {
					before := word[:alphaIdx]
					target := string(word[alphaIdx])
					after := ""
					if alphaIdx+1 < len(word) {
						after = word[alphaIdx+1:]
					}
					parts = append(parts, before+highlightStyle.Render(target)+after)
				} else {
					parts = append(parts, word)
				}
			} else {
				// Word mode - show typed chars and highlight next char
				targetAlphas := getAlphanumerics(word)
				typedLen := len(m.charBuffer)

				var wordParts strings.Builder
				alphaCount := 0
				for j, r := range word {
					if unicode.IsLetter(r) || unicode.IsDigit(r) {
						if alphaCount < typedLen {
							// Already typed - check if correct
							if alphaCount < len(m.charBuffer) && strings.EqualFold(string(m.charBuffer[alphaCount]), string(r)) {
								wordParts.WriteString(successStyle.Render(string(r)))
							} else if alphaCount < len(m.charBuffer) {
								wordParts.WriteString(errorStyle.Render(string(r)))
							}
						} else if alphaCount == typedLen {
							// Current char to type - highlight
							wordParts.WriteString(highlightStyle.Render(string(r)))
						} else {
							// Future char
							wordParts.WriteString(string(word[j]))
						}
						alphaCount++
					} else {
						// Non-alphanumeric char
						if alphaCount <= typedLen {
							wordParts.WriteString(dimStyle.Render(string(r)))
						} else {
							wordParts.WriteString(string(r))
						}
					}
				}
				// Show typed buffer indicator if fully typed (waiting for space)
				if typedLen >= len(targetAlphas) {
					parts = append(parts, wordParts.String()+"_")
				} else {
					parts = append(parts, wordParts.String())
				}
			}
		} else {
			// Future word - grayed out
			parts = append(parts, futureStyle.Render(word))
		}
	}
	return strings.Join(parts, " ")
}

// renderPastLine renders a past lyric line with colored words based on hits
func (m model) renderPastLine(lyricIdx int, dimStyle, errorStyle, successStyle lipgloss.Style) string {
	if lyricIdx < 0 || lyricIdx >= len(m.lyrics) {
		return ""
	}
	text := m.lyrics[lyricIdx].Text
	if text == "" {
		return ""
	}

	words := strings.Fields(text)
	if len(words) == 0 {
		return ""
	}

	hits, hasHits := m.lineWordHits[lyricIdx]
	bufs, hasBufs := m.lineWordBufs[lyricIdx]

	var parts []string
	hitIdx := 0 // index into hits array (only counts typable words)
	for _, word := range words {
		if !hasAlphanumeric(word) {
			// Non-typable word - dim
			parts = append(parts, dimStyle.Render(word))
		} else if !hasHits || hitIdx >= len(hits) {
			// No hit data or missed (not typed at all) - dim gray
			parts = append(parts, dimStyle.Render(word))
			hitIdx++
		} else if hits[hitIdx] {
			// Hit - green
			parts = append(parts, successStyle.Render(word))
			hitIdx++
		} else {
			// Miss - need to determine char vs word mode rendering
			if m.charMode || !hasBufs || hitIdx >= len(bufs) {
				parts = append(parts, renderCharModeMiss(word, dimStyle, errorStyle))
			} else {
				parts = append(parts, renderWordModeMiss(word, bufs[hitIdx], dimStyle, errorStyle, successStyle))
			}
			hitIdx++
		}
	}
	return strings.Join(parts, " ")
}

func main() {
	_ = godotenv.Load() // Load .env file if present

	p := tea.NewProgram(model{lastTick: time.Now(), loading: true, charMode: true}, tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Printf("Error: %v", err)
	}
}
