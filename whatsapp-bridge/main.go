package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Per-instance configuration, read once at startup. One checkout can serve
// several WhatsApp accounts by running a bridge per account, each with its own
// store directory and port. The defaults reproduce the original
// single-account layout, so an install that sets nothing is unaffected.
//
// Two bridges must never share a store directory: store/whatsapp.db holds the
// device identity and Signal session, and two processes driving one session
// corrupt it and can get the device unlinked.
var (
	instanceName = envOr("WHATSAPP_INSTANCE_NAME", "whatsapp")
	storeDir     = envOr("WHATSAPP_STORE_DIR", "store")
	bridgePort   = envIntOr("WHATSAPP_BRIDGE_PORT", 8080)
)

// expectedNumber, when set, is the phone number this instance is supposed to
// be linked to. Which account a bridge actually serves is decided by whichever
// phone scans the QR code -- the instance name is only a label -- so without
// this there is nothing to catch scanning the wrong phone and quietly filling
// store-us with the Brazilian account.
var expectedNumber = os.Getenv("WHATSAPP_ACCOUNT_NUMBER")

// Free text describing whose account this is, passed on to the model so it can
// pick the right one. "Work number, colleagues and clients" beats "work".
var instanceDescription = os.Getenv("WHATSAPP_INSTANCE_DESCRIPTION")

// instancesFile is read relative to whatsapp-bridge/, which is where the
// bridge already expects to be started from.
var instancesFile = envOr("WHATSAPP_INSTANCES_FILE", "instances.conf")

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envSet(key string) bool {
	return os.Getenv(key) != ""
}

// loadInstance applies the named entry from instances.conf, so starting an
// account is `go run main.go us` rather than three environment variables.
// Explicitly exported variables still win.
//
// Format is comma-separated, with the description in double quotes so its own
// commas are no problem. Spacing around the commas is ignored. Leave the
// number empty or write "-" to skip the check.
//
//	# name, port, number, description
//	personal, 8080, 15555550134, "Personal US number, family and friends"
//	work,     8081, -,           "Work number, colleagues and clients"
func loadInstance(name string) error {
	data, err := os.ReadFile(instancesFile)
	if err != nil {
		return fmt.Errorf("cannot read %s: %v", instancesFile, err)
	}

	var known []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Settings lines live in the same file; they are not accounts and
		// must not appear in the list of names a typo is compared against.
		if _, _, isSetting := settingLine(line); isSetting {
			continue
		}

		// At most four parts, so commas inside the description survive
		// whether or not it is quoted.
		parts := strings.SplitN(line, ",", 4)
		entryName := unquote(parts[0])
		known = append(known, entryName)
		if entryName != name {
			continue
		}
		if len(parts) < 2 {
			return fmt.Errorf("%s: %q has no port. Expected: name, port, number, \"description\"",
				instancesFile, name)
		}

		port, err := strconv.Atoi(unquote(parts[1]))
		if err != nil {
			return fmt.Errorf("%s: %q has %q where a port number should be",
				instancesFile, name, strings.TrimSpace(parts[1]))
		}

		if !envSet("WHATSAPP_INSTANCE_NAME") {
			instanceName = name
		}
		if !envSet("WHATSAPP_STORE_DIR") {
			storeDir = "store-" + name
		}
		if !envSet("WHATSAPP_BRIDGE_PORT") {
			bridgePort = port
		}

		// The number is optional. Rather than trapping anyone who writes
		// `personal, 8080, "My US number"` and turning their description
		// into a phone number, only take it if it looks like one.
		rest := parts[2:]
		if len(rest) > 0 {
			third := unquote(rest[0])
			switch {
			case third == "" || third == "-":
				rest = rest[1:]
			case len(normalizeNumber(third)) >= minPhoneDigits:
				if !envSet("WHATSAPP_ACCOUNT_NUMBER") {
					expectedNumber = third
				}
				rest = rest[1:]
			}
		}
		if len(rest) > 0 {
			instanceDescription = unquote(strings.Join(rest, ","))
		}
		return nil
	}

	return fmt.Errorf("%s: no account named %q. Found: %s",
		instancesFile, name, strings.Join(known, ", "))
}

// loadSettings applies whole-file settings from instances.conf — lines of the
// form `key = value`, which apply to every account rather than describing one.
// Account lines always contain commas, so the two never collide.
//
// This exists so a media directory can be set once in the file instead of
// being typed on the command line at every launch.
func loadSettings() {
	data, err := os.ReadFile(instancesFile)
	if err != nil {
		return
	}

	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := settingLine(line)
		if !ok {
			continue
		}

		switch key {
		case "media_dir":
			// An exported variable still wins, as everywhere else.
			if !envSet("WHATSAPP_MEDIA_DIR") {
				mediaDir = expandHome(value)
			}
		}
	}
}

// settingLine reports whether a line is `key = value` rather than an account.
//
// The test is a comma before the "=", not anywhere in the line: a perfectly
// reasonable folder name contains a comma, and treating the whole line as an
// account because of one would silently drop the setting.
func settingLine(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}

	key, value, found := strings.Cut(line, "=")
	if !found || strings.Contains(key, ",") {
		return "", "", false
	}
	return strings.TrimSpace(key), unquote(value), true
}

// unquote trims surrounding whitespace and a matching pair of double quotes,
// so the quotes around a description are optional rather than load-bearing.
func unquote(field string) string {
	field = strings.TrimSpace(field)
	if len(field) >= 2 && strings.HasPrefix(field, `"`) && strings.HasSuffix(field, `"`) {
		field = field[1 : len(field)-1]
	}
	return strings.TrimSpace(field)
}

// Shortest run of digits still treated as a phone number rather than the
// first word of a description. Real numbers with a country code are longer.
const minPhoneDigits = 7

// normalizeNumber strips the punctuation people write phone numbers with, so
// "+55 11 99999-8888" and "5511999998888" compare equal.
func normalizeNumber(number string) string {
	var digits strings.Builder
	for _, r := range number {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	return digits.String()
}

// confirmAccount reports which number actually answered the QR scan, and stops
// if it is not the one this instance expects. Continuing would sync a whole
// account into the wrong store under the wrong name.
func confirmAccount(client *whatsmeow.Client) error {
	if client.Store.ID == nil {
		return fmt.Errorf("not logged in")
	}
	linked := client.Store.ID.User

	fmt.Printf("\nInstance %q is linked to +%s\n", instanceName, linked)

	if expectedNumber != "" && normalizeNumber(expectedNumber) != normalizeNumber(linked) {
		return fmt.Errorf(
			"wrong account: %q expects +%s but the QR code was scanned by +%s.\n"+
				"Nothing has been synced. Either scan with the other phone, or correct the\n"+
				"number for %q in instances.conf. To start over, delete %s and run again",
			instanceName, normalizeNumber(expectedNumber), linked, instanceName, storeDir)
	}

	// Recorded so the MCP server can tell the model which account it is
	// reading, rather than trusting the label.
	record := map[string]string{
		"instance":    instanceName,
		"description": instanceDescription,
		"number":      linked,
		"push_name":   client.Store.PushName,
		"linked_at":   time.Now().Format(time.RFC3339),
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return nil // identity is confirmed; failing to cache it is not fatal
	}
	os.WriteFile(storePath("instance.json"), encoded, 0644)

	return nil
}

// envIntOr falls back on an unparseable value rather than failing, so a typo
// in a port number cannot stop the bridge from starting.
func envIntOr(key string, fallback int) int {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		fmt.Printf("Ignoring %s=%q: not a number, using %d\n", key, value, fallback)
		return fallback
	}
	return parsed
}

// storePath builds a path inside this instance's store directory.
func storePath(elem ...string) string {
	return filepath.Join(append([]string{storeDir}, elem...)...)
}

// mediaDir is where downloaded attachments are written. Empty means the old
// behaviour: inside the store, which is fine for the database but buries PDFs
// and photos in the repo where other applications will not look for them.
var mediaDir = expandHome(os.Getenv("WHATSAPP_MEDIA_DIR"))

// expandHome resolves a leading ~/ into the home directory.
//
// A shell does this before the program ever runs, but a value written in
// instances.conf or a JSON config never passes through a shell, so it would
// otherwise arrive as a literal tilde and create a directory called "~".
//
// Only "~" and "~/..." are handled. A shell also understands "~someuser", and
// deliberately not imitating that halfway is why checkMediaDir exists.
func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	return path
}

// checkMediaDir rejects a path that still starts with ~ after expansion.
//
// "~someuser/Documents" means another person's home folder to a shell, but
// nothing here can resolve it. Silently creating a folder literally named
// "~someuser" would scatter downloads somewhere nobody would think to look.
func checkMediaDir() error {
	if !strings.HasPrefix(mediaDir, "~") {
		return nil
	}
	return fmt.Errorf(
		"media_dir %q cannot be resolved.\n"+
			"Only ~/ is understood, meaning your own home folder.\n"+
			"Write the path out in full instead, for example:\n"+
			"    media_dir = /Users/you/Documents/WhatsApp downloads",
		mediaDir)
}

// mediaPath returns the directory for one chat's downloaded attachments.
//
// When a media directory is configured, the account name is part of the path.
// A direct chat is identified by the other person's JID, which is the same
// string on every account, so two accounts sharing a media directory would
// otherwise overwrite each other's copy of "Document.pdf" from the same sender.
func mediaPath(chatJID string) string {
	if mediaDir == "" {
		return storePath(chatJID)
	}
	return filepath.Join(mediaDir, instanceName, chatJID)
}

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", "file:"+storePath("messages.db")+"?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database.
//
// last_message_time only ever moves forward. History sync and on-demand
// backfill both arrive as batches of old messages, and a plain INSERT OR
// REPLACE lets one of those drag a chat backwards in the list_chats ordering.
// strftime normalises the stored offset, so the comparison survives a machine
// that changes timezone.
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		 ON CONFLICT(jid) DO UPDATE SET
			name = excluded.name,
			last_message_time = CASE
				WHEN chats.last_message_time IS NULL
					OR strftime('%s', excluded.last_message_time) > strftime('%s', chats.last_message_time)
				THEN excluded.last_message_time
				ELSE chats.last_message_time
			END`,
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages 
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// For now, we're ignoring non-text messages
	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err)
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		fmt.Println("Media uploaded", resp)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(mediaPath[strings.LastIndex(mediaPath, "/")+1:]),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	_, err = client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}

// extractMediaInfo describes the attachment on a message, if it has one.
//
// The generated names are built from sentAt — when the message was sent — and
// not from the clock at the moment the row is written. History sync writes
// months of messages in one burst, so the clock would date every attachment in
// a chat to the sync and sort them into one indistinguishable heap.
//
// These names are still not unique: they have one-second resolution, and a
// document arrives with whatever name the sender gave it. mediaFileName is
// what makes the file on disk unique.
func extractMediaInfo(msg *waProto.Message, sentAt time.Time) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	stamp := sentAt.Format("20060102_150405")

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + stamp + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + stamp + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + stamp + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + stamp
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// mediaFileName is the name one message's attachment is saved under.
//
// The name stored on the message is not unique. Generated names have
// one-second resolution, and history sync writes far more than one attachment
// per second, so a chat ends up holding many messages that all claim to be
// image_20260901_135344.jpg. Documents are worse: two people sending
// "Contract.pdf" collide however far apart they were sent.
//
// That mattered more than a lost file. downloadMedia treats an existing file
// as already downloaded and returns it without fetching anything, so asking
// for the second image handed back the first image's bytes under the second
// message's ID — the wrong picture, silently, with nothing in the logs.
//
// A message ID is half the primary key of messages, so prefixing it makes the
// name unique inside the chat's directory and leaves the sender's own filename
// readable after it.
func mediaFileName(messageID, filename string) string {
	return pathComponent(messageID) + "_" + pathComponent(filename)
}

// pathComponent reduces a string to a single path element.
//
// A document filename arrives from the network like everything else here, and
// "../../../../Library/LaunchAgents/x.plist" is a legal thing for a sender to
// name a file. Base leaves ordinary names — including the spaces, commas and
// accents real documents have — untouched.
func pathComponent(s string) string {
	s = filepath.Base(strings.ReplaceAll(s, "\\", "/"))
	if s == "." || s == ".." || s == string(filepath.Separator) {
		return "_"
	}
	return s
}

// messageTypeName names the fields actually set on a message, so a message the
// bridge cannot store says what it was instead of vanishing. Reading it out of
// the protobuf rather than a hand-written switch means a message type added
// upstream still gets named rather than logged as "unknown".
func messageTypeName(msg *waProto.Message) string {
	if msg == nil {
		return "nil"
	}
	var names []string
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		// Present on nearly every message and never the interesting part.
		if fd.Name() != "messageContextInfo" {
			names = append(names, string(fd.Name()))
		}
		return true
	})
	if len(names) == 0 {
		return "empty"
	}
	sort.Strings(names)
	return strings.Join(names, "+")
}

// storeMessageEvent persists one parsed message and reports what it stored.
//
// The live handler and history sync both go through here so the two cannot
// drift apart on which message types they understand — a divergence that
// silently cost this install messages that only history sync ever carried.
func storeMessageEvent(messageStore *MessageStore, chatJID string, msg *events.Message, logger waLog.Logger) (content, mediaType, filename string, stored bool) {
	content = extractTextContent(msg.Message)
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message, msg.Info.Timestamp)

	if content == "" && mediaType == "" {
		// Usually harmless — reactions, receipts and revocations have nothing
		// to store. But a silent drop here is indistinguishable from a message
		// that never arrived, and telling those two apart after the fact is
		// expensive, so say which type went unstored.
		// Infof, not Debugf: the client logger runs at INFO, and a Debug line
		// here never printed, which made drops invisible in practice.
		logger.Infof("Not storing %s in %s: no text or media (%s)",
			msg.Info.ID, chatJID, messageTypeName(msg.Message))
		return "", "", "", false
	}

	err := messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		msg.Info.Sender.User,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)
	if err != nil {
		logger.Warnf("Failed to store message %s in %s: %v", msg.Info.ID, chatJID, err)
		return "", "", "", false
	}

	return content, mediaType, filename, true
}

// storeConversation persists one history sync conversation and reports how
// many messages it stored and skipped.
//
// The chat row goes in first and unconditionally: messages hold a foreign key
// to chats(jid), so a message inserted before its chat is rejected outright.
// On a fresh store that is every message in the batch.
//
// The chat timestamp is the newest message in the batch. It used to come from
// conversation.Messages[0], which also meant one unusable message at the head
// discarded the whole conversation.
func storeConversation(messageStore *MessageStore, chatJID, name string, msgs []*events.Message, logger waLog.Logger) (stored, skipped int) {
	if len(msgs) == 0 {
		return 0, 0
	}

	var latest time.Time
	for _, evt := range msgs {
		if evt.Info.Timestamp.After(latest) {
			latest = evt.Info.Timestamp
		}
	}

	if err := messageStore.StoreChat(chatJID, name, latest); err != nil {
		// Without the chat row every message below would fail its foreign key,
		// so report the whole batch as skipped rather than logging once per
		// message about a problem that is not the message's.
		logger.Warnf("Failed to store chat %s, skipping its %d messages: %v", chatJID, len(msgs), err)
		return 0, len(msgs)
	}

	for _, evt := range msgs {
		content, mediaType, filename, ok := storeMessageEvent(messageStore, chatJID, evt, logger)
		if !ok {
			skipped++
			continue
		}

		stored++
		if mediaType != "" {
			logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
				evt.Info.Timestamp.Format("2006-01-02 15:04:05"), evt.Info.Sender.User, chatJID, mediaType, filename, content)
		} else {
			logger.Infof("Stored message: [%s] %s -> %s: %s",
				evt.Info.Timestamp.Format("2006-01-02 15:04:05"), evt.Info.Sender.User, chatJID, content)
		}
	}

	return stored, skipped
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := msg.Info.Sender.User

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	content, mediaType, filename, stored := storeMessageEvent(messageStore, chatJID, msg, logger)
	if !stored {
		return
	}

	// Log message reception
	timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
	direction := "←"
	if msg.Info.IsFromMe {
		direction = "→"
	}

	// Log based on message type
	if mediaType != "" {
		fmt.Printf("[%s] %s %s: [%s: %s] %s\n", timestamp, direction, sender, mediaType, filename, content)
	} else if content != "" {
		fmt.Printf("[%s] %s %s: %s\n", timestamp, direction, sender, content)
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := mediaPath(strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Generate a local path for the file. The name on the message is not
	// unique within a chat, so it is not what the file is saved under.
	localName := mediaFileName(messageID, filename)
	localPath = filepath.Join(chatDir, localName)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, localName, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client
	mediaData, err := client.Download(context.Background(), downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, localName, absPath, nil
}

// Extract direct path from a WhatsApp media URL
// extractDirectPathFromURL recovers the media direct path from a stored URL.
//
// The query string is part of the path, not decoration: ccb/oh/oe carry the
// CDN signature and expiry. whatsmeow builds the download URL as
//
//	https://<host><directPath>&hash=...&mms-type=...
//
// appending with "&", so it expects the "?..." to already be there. Dropping
// the query yields a URL with no "?" at all and the CDN answers 403.
func extractDirectPathFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Path == "" {
		return rawURL // Return original URL if parsing fails
	}

	directPath := parsed.Path
	if parsed.RawQuery != "" {
		directPath += "?" + parsed.RawQuery
	}

	return directPath
}

// listenAddr is loopback only. The API includes /api/send and serves media
// from a personal account; on all interfaces, anyone on the same Wi-Fi could
// call it. Both consumers -- the MCP server and curl checks -- run on this Mac.
func listenAddr(port int) string {
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// claimPort binds the API port before WhatsApp is contacted. If the port is
// taken, another bridge -- often the same account left running in a Terminal
// while a launch agent starts it again -- is already up, and connecting would
// run two copies of one session. Failing here keeps that from happening.
func claimPort(port int) (net.Listener, error) {
	ln, err := net.Listen("tcp", listenAddr(port))
	if err != nil {
		return nil, fmt.Errorf("port %d is already in use, probably by another bridge for this account; stop it first: %w", port, err)
	}
	return ln, nil
}

// Start a REST API server to expose the WhatsApp client functionality
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, listener net.Listener) {
	// Handler for sending messages
	http.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		fmt.Println("Received request to send message", req.Message, req.MediaPath)

		// Send the message
		success, message := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath)
		fmt.Println("Message sent", success, message)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	// Handler for downloading media
	http.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	})

	// Start the server
	fmt.Printf("Starting REST API server on %s...\n", listener.Addr())

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := http.Serve(listener, nil); err != nil {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

func main() {
	// First, so every line below lands in the day's log when running
	// unattended (see logs.go).
	if err := startDailyLog(); err != nil {
		fmt.Printf("Error: cannot write logs: %v\n", err)
		os.Exit(1)
	}

	// Say which account this process serves, so two bridges in two terminals
	// are told apart at a glance.
	loadSettings()

	if err := checkMediaDir(); err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}

	// `go run main.go us` selects an instance from instances.conf.
	if len(os.Args) > 1 {
		if err := loadInstance(os.Args[1]); err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
	}

	fmt.Printf("Instance: %s   store: %s   port: %d\n", instanceName, storeDir, bridgePort)
	if expectedNumber != "" {
		fmt.Printf("Expecting account: +%s\n", normalizeNumber(expectedNumber))
	}
	// Where attachments land is worth stating: it is the one path a person
	// needs to find from outside this program.
	if mediaDir != "" {
		fmt.Printf("Downloads: %s\n", filepath.Join(mediaDir, instanceName))
	} else {
		fmt.Printf("Downloads: %s (set media_dir in %s to change)\n", storeDir, instancesFile)
	}

	listener, err := claimPort(bridgePort)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}

	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		os.Exit(1)
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:"+storePath("whatsapp.db")+"?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		os.Exit(1)
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			os.Exit(1)
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		os.Exit(1)
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		os.Exit(1)
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut, *events.ClientOutdated:
			// whatsmeow deletes the link concurrently with LoggedOut, so
			// hand these to main to disconnect and exit rather than exiting here.
			if msg, ok := needsPersonMessage(evt); ok {
				select {
				case needsPerson <- msg:
				default:
				}
			}
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil && unattended {
		// A QR code shown to no one is wasted: each one is a fresh request to
		// WhatsApp, repeated for three minutes and then again on every restart.
		stopForPerson(fmt.Sprintf("%q is not linked to a phone. Link it in Terminal: go run main.go %s", instanceName, instanceName))
	} else if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			os.Exit(1)
		}

		// Print QR code for pairing with phone
		for evt := range qrChan {
			if evt.Event == "code" {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			} else if evt.Event == "success" {
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			os.Exit(1)
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			os.Exit(1)
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		// An expired link or an outdated client shows up here first, as a
		// connect failure that also raises LoggedOut or ClientOutdated. Those
		// need a person; anything else may be transient (no network yet at
		// boot) and is worth retrying.
		select {
		case msg := <-needsPerson:
			stopForPerson(msg)
		default:
		}
		logger.Errorf("Failed to establish stable connection")
		os.Exit(1)
	}

	// Confirm which account actually answered the QR scan before syncing
	// anything into this instance's store.
	if err := confirmAccount(client); err != nil {
		client.Disconnect()
		stopForPerson(err.Error())
	}

	fmt.Println("\n✓ Connected to WhatsApp!")

	// Start REST API server
	startRESTServer(client, messageStore, listener)

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal, or for WhatsApp to end the session for
	// good (link ended, or this client version refused). Staying up after
	// either would keep the API answering while nothing new could ever
	// arrive -- a bridge that looks healthy and is not.
	select {
	case <-exitChan:
		fmt.Println("Disconnecting...")
		client.Disconnect()
	case msg := <-needsPerson:
		client.Disconnect()
		stopForPerson(msg)
	}
}

// unattended is set by the launch agent (always-on.sh). It means no one is
// watching the output, so nothing that needs a person -- a QR code above all
// -- should be attempted.
var unattended = os.Getenv("WHATSAPP_UNATTENDED") != ""

// needsPerson carries, from whatsmeow's event handler to main, the reason a
// session has ended in a way that retrying cannot fix.
var needsPerson = make(chan string, 1)

// needsPersonMessage says whether a whatsmeow event ends the session for good,
// and what a person must do about it.
//
// ClientOutdated (405) means WhatsApp refuses the web client version that
// whatsmeow hardcodes. whatsmeow keeps the socket open and the bridge used to
// keep serving its API, so on 2026-12-07 both bridges reported "running" for a
// night while receiving nothing. Only a whatsmeow update fixes it.
func needsPersonMessage(evt interface{}) (string, bool) {
	switch evt.(type) {
	case *events.LoggedOut:
		return fmt.Sprintf("%q was logged out by the phone, or its link expired. Re-link it in Terminal: go run main.go %s", instanceName, instanceName), true
	case *events.ClientOutdated:
		return fmt.Sprintf("%q was refused by WhatsApp as an outdated client (405, version %s). Update whatsmeow: in whatsapp-bridge/, go get go.mau.fi/whatsmeow@latest && go mod tidy, then ./always-on.sh restart", instanceName, wastore.GetWAVersion()), true
	}
	return "", false
}

// stopForPerson exits for a problem only a person can fix. The exit code is 0
// on purpose: the launch agent restarts the bridge only when it exits
// non-zero, so this stops it instead of retrying something that cannot work.
// Every other failure exits 1 and is retried.
func stopForPerson(msg string) {
	fmt.Printf("\nNEEDS ATTENTION: %s\n", msg)
	os.Exit(0)
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	skippedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// ParseWebMessage gives history sync the same unwrapping the live path
		// gets from UnwrapRaw: deviceSent, ephemeral, view-once,
		// documentWithCaption, and edits. Reading fields straight off the raw
		// WebMessageInfo instead — as this did — meant an edited message
		// arrived as a bare protocolMessage, produced no text, and was dropped
		// without a trace. Anything that understands a live message now
		// understands a history one; keep it that way.
		parsed := make([]*events.Message, 0, len(conversation.GetMessages()))
		for _, msg := range conversation.GetMessages() {
			if msg == nil || msg.Message == nil {
				continue
			}

			evt, err := client.ParseWebMessage(jid, msg.Message)
			if err != nil {
				logger.Warnf("Failed to parse history message in %s: %v", chatJID, err)
				skippedCount++
				continue
			}
			parsed = append(parsed, evt)
		}

		stored, skipped := storeConversation(messageStore, chatJID, name, parsed, logger)
		syncedCount += stored
		skippedCount += skipped
	}

	fmt.Printf("History sync complete. Stored %d messages, skipped %d.\n", syncedCount, skippedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}
