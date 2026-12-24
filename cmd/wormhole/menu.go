package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/grunclepug/wormhole/internal/clip"
	"github.com/grunclepug/wormhole/internal/menu"
)

func runMenu(ctx context.Context, _ []string) error {
	root := buildRootMenu()
	controller := menu.NewMenuController(root)
	return controller.Run(ctx)
}

func buildRootMenu() *menu.Menu {
	return &menu.Menu{
		Title:       "Main Menu",
		Description: "Choose an operation mode to begin:",
		Items: []*menu.MenuItem{
			{
				Key:     "1",
				Title:   "Send",
				Summary: "Send files, folders, text, clipboard, host tunnel or SSH",
				SubMenu: buildSendMenu(),
				Help: menu.HelpDoc{
					Title:       "Send Operations",
					Description: "Outbound transfer and hosting capabilities. Allows sending files, folders, text snippets, and clipboard content, or hosting encrypted reverse TCP tunnels and ephemeral SSH sessions.",
					Command:     "wormhole send / clip / tunnel / ssh --serve",
					Options: []menu.OptionDoc{
						{Flag: "Send File", Description: "Securely transmit an individual file"},
						{Flag: "Send Directory", Description: "Pack and transmit an entire directory as a zip/tar"},
						{Flag: "Send Text Message", Description: "Transmit a secret text message inline"},
						{Flag: "Send Clipboard", Description: "Read system clipboard and transmit"},
						{Flag: "Host TCP Tunnel", Description: "Forward a local port (e.g. 8080) over encrypted tunnel"},
						{Flag: "Host Ephemeral SSH", Description: "Expose SSH port 22 through Wormhole without public IPs"},
					},
					HowToUse: "Select 'Send' to view all outbound transfer and hosting options.\nPress [Enter] to navigate into the Send submenu.",
					Examples: []string{
						"wormhole send myfile.pdf",
						"wormhole clip",
						"wormhole tunnel 8080",
						"wormhole ssh --serve",
					},
				},
			},
			{
				Key:     "2",
				Title:   "Receive",
				Summary: "Receive files, text, clipboard, or connect to tunnels & SSH",
				SubMenu: buildReceiveMenu(),
				Help: menu.HelpDoc{
					Title:       "Receive Operations",
					Description: "Inbound transfer and client connection options. Allows receiving files, text messages, clipboard payloads, connecting to forwarded TCP ports, or opening SSH sessions.",
					Command:     "wormhole receive / clip receive / tunnel --listen / ssh",
					Options: []menu.OptionDoc{
						{Flag: "Receive Payload", Description: "Receive incoming file, folder, or message using code"},
						{Flag: "Receive Clipboard", Description: "Copy incoming text directly into system clipboard"},
						{Flag: "Connect Tunnel", Description: "Bind local port to remote peer's exposed port"},
						{Flag: "Connect SSH", Description: "Open terminal SSH shell through encrypted tunnel"},
					},
					HowToUse: "Select 'Receive' to view all incoming connection options.\nPress [Enter] to open the Receive submenu.",
					Examples: []string{
						"wormhole receive 7-guitarist-revenge",
						"wormhole clip receive 7-guitarist-revenge",
						"wormhole tunnel --listen 8080 7-guitarist-revenge",
						"wormhole ssh user@7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "3",
				Title:   "Realtime & Two-Way",
				Summary: "Bidirectional encrypted terminal chat or one-way streaming",
				SubMenu: buildChatMenu(),
				Help: menu.HelpDoc{
					Title:       "Realtime & Two-Way Operations",
					Description: "Interactive encrypted terminal chat and streaming pipelines between two endpoints using SPAKE2 encryption.",
					Command:     "wormhole chat / wormhole listen",
					Options: []menu.OptionDoc{
						{Flag: "Terminal Chat", Description: "Live interactive encrypted two-way chat"},
						{Flag: "Listen Only", Description: "One-way stream listening, piped directly to stdout"},
					},
					HowToUse: "Select 'Realtime & Two-Way' to communicate interactively in real-time.\nPress [Enter] to open the submenu.",
					Examples: []string{
						"wormhole chat",
						"wormhole chat 7-guitarist-revenge",
						"wormhole listen 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "4",
				Title:   "Relay Server",
				Summary: "Run self-hosted WebSocket mailbox and TCP transit server",
				SubMenu: buildRelayMenu(),
				Help: menu.HelpDoc{
					Title:       "Standalone Relay Server",
					Description: "Run an embedded, self-contained WebSocket rendezvous mailbox and TCP transit helper server for offline or air-gapped private networks.",
					Command:     "wormhole relay [options]",
					Options: []menu.OptionDoc{
						{Flag: "--ws-port <port>", Description: "Mailbox WebSocket port (default: 4000)"},
						{Flag: "--transit-port <port>", Description: "Transit Helper TCP port (default: 4001)"},
						{Flag: "--host <addr>", Description: "Listen interface address (default: 0.0.0.0)"},
					},
					HowToUse: "Select to launch your own Wormhole infrastructure on your local LAN or VPS.\nClients can then connect using --relay-url and --transit-helper.",
					Examples: []string{
						"wormhole relay",
						"wormhole relay --ws-port 4000 --transit-port 4001",
					},
				},
			},
			{
				Key:     "q",
				Title:   "Quit / Exit",
				Summary: "Exit the interactive menu and return to shell",
				Action: func(ctx context.Context, m *menu.MenuController) error {
					return nil
				},
				Help: menu.HelpDoc{
					Title:       "Quit",
					Description: "Exits the interactive menu interface and restores your standard terminal prompt.",
					Command:     "exit",
					HowToUse:    "Press [Enter] or [q] to exit immediately.",
				},
			},
		},
	}
}

// Submenu: Send
func buildSendMenu() *menu.Menu {
	return &menu.Menu{
		Title:       "Send Menu",
		Description: "Select an outbound transfer or hosting mode:",
		Items: []*menu.MenuItem{
			{
				Key:     "1",
				Title:   "Send File",
				Summary: "Transfer an individual file securely",
				Action:  actionSendFile,
				Help: menu.HelpDoc{
					Title:       "Send File",
					Description: "Transfers an individual file securely to a remote recipient using end-to-end SPAKE2 encryption and direct P2P/transit streaming.",
					Command:     "wormhole send [options] <filepath>",
					Options: []menu.OptionDoc{
						{Flag: "--qr", Description: "Render terminal ASCII QR code for mobile camera"},
						{Flag: "-c, --code <code>", Description: "Use a predefined custom wormhole code"},
						{Flag: "-0, --zeromode", Description: "Use channel '0-' for automated/zero-security transfers"},
					},
					HowToUse: "1. Specify local file path.\n2. Optional: choose QR code or custom code.\n3. Share the generated code with recipient.\n4. Transfer begins upon acceptance.",
					Examples: []string{
						"wormhole send report.pdf",
						"wormhole send --qr image.png",
						"wormhole send -c mycode data.tar.gz",
					},
				},
			},
			{
				Key:     "2",
				Title:   "Send Directory",
				Summary: "Compress and send a whole folder",
				Action:  actionSendDirectory,
				Help: menu.HelpDoc{
					Title:       "Send Directory",
					Description: "Automatically compresses a directory tree into a zip/tar archive and streams it directly to the receiver.",
					Command:     "wormhole send [options] <dirpath>",
					Options: []menu.OptionDoc{
						{Flag: "--qr", Description: "Render terminal ASCII QR code for mobile camera"},
						{Flag: "-c, --code <code>", Description: "Use a predefined custom wormhole code"},
						{Flag: "-0, --zeromode", Description: "Use channel '0-' for automated transfers"},
					},
					HowToUse: "1. Enter directory path.\n2. Wormhole packages and encrypts the directory contents.\n3. Recipient unpacks files automatically upon receipt.",
					Examples: []string{
						"wormhole send ./my-project",
						"wormhole send --qr ~/Documents",
					},
				},
			},
			{
				Key:     "3",
				Title:   "Send Text Message",
				Summary: "Send a quick inline message or password",
				Action:  actionSendText,
				Help: menu.HelpDoc{
					Title:       "Send Text Message",
					Description: "Transfers a small text string, password, token, or snippet without creating an on-disk file.",
					Command:     "wormhole send --text <message>",
					Options: []menu.OptionDoc{
						{Flag: "--text <msg>", Description: "Text string to send"},
						{Flag: "--qr", Description: "Render ASCII QR code"},
						{Flag: "-c, --code <code>", Description: "Custom wormhole code"},
					},
					HowToUse: "1. Type or paste your message text.\n2. Recipient receives and views message in terminal with: wormhole receive <code>.",
					Examples: []string{
						"wormhole send --text 'Secret API Key: 98124'",
						"wormhole send --text 'Meet at 5pm' --qr",
					},
				},
			},
			{
				Key:     "4",
				Title:   "Send System Clipboard",
				Summary: "Transmit system clipboard contents",
				Action:  actionSendClipboard,
				Help: menu.HelpDoc{
					Title:       "Send Clipboard",
					Description: "Directly reads system clipboard (Wayland, X11, macOS, Windows) and streams contents to remote peer without temporary files.",
					Command:     "wormhole clip",
					Options: []menu.OptionDoc{
						{Flag: "--qr", Description: "Render ASCII QR code"},
						{Flag: "-c, --code <code>", Description: "Custom wormhole code"},
					},
					HowToUse: "1. Copy anything on your machine.\n2. Run Send Clipboard.\n3. Recipient runs: wormhole clip receive <code> to paste directly into their clipboard!",
					Examples: []string{
						"wormhole clip",
						"wormhole clip --qr",
					},
				},
			},
			{
				Key:     "5",
				Title:   "Host TCP Tunnel",
				Summary: "Forward a local TCP port to remote peer",
				Action:  actionHostTunnel,
				Help: menu.HelpDoc{
					Title:       "Host TCP Tunnel",
					Description: "Reverse-proxies a local TCP listening port (e.g. web server 8080 or database 5432) through an encrypted Wormhole tunnel to a remote client.",
					Command:     "wormhole tunnel <target-port>",
					Options: []menu.OptionDoc{
						{Flag: "<target-port>", Description: "Local TCP port to expose"},
						{Flag: "--qr", Description: "Render ASCII QR code"},
						{Flag: "-c, --code <code>", Description: "Custom wormhole code"},
					},
					HowToUse: "1. Enter local port number to expose.\n2. Share the generated code with peer.\n3. Peer connects via 'Connect to TCP Tunnel'.",
					Examples: []string{
						"wormhole tunnel 8080",
						"wormhole tunnel 3000 --qr",
					},
				},
			},
			{
				Key:     "6",
				Title:   "Host Ephemeral SSH",
				Summary: "Expose SSH daemon port 22 through Wormhole",
				Action:  actionHostSSH,
				Help: menu.HelpDoc{
					Title:       "Host Ephemeral SSH Server",
					Description: "Exposes local sshd (port 22) through an encrypted Wormhole tunnel. Enables remote terminal login through NATs and firewalls with zero open inbound ports.",
					Command:     "wormhole ssh --serve",
					Options: []menu.OptionDoc{
						{Flag: "--serve", Description: "Start hosting local SSH port"},
						{Flag: "--qr", Description: "Render ASCII QR code"},
						{Flag: "-c, --code <code>", Description: "Custom wormhole code"},
					},
					HowToUse: "1. Start SSH host.\n2. Peer connects using: wormhole ssh <user>@<code>.",
					Examples: []string{
						"wormhole ssh --serve",
						"wormhole ssh --serve --qr",
					},
				},
			},
			{
				Key:     "b",
				Title:   "← Back",
				Summary: "Return to previous menu",
			},
		},
	}
}

// Submenu: Receive
func buildReceiveMenu() *menu.Menu {
	return &menu.Menu{
		Title:       "Receive Menu",
		Description: "Select an inbound transfer or connection mode:",
		Items: []*menu.MenuItem{
			{
				Key:     "1",
				Title:   "Receive Payload",
				Summary: "Receive incoming file, folder, or message",
				Action:  actionReceivePayload,
				Help: menu.HelpDoc{
					Title:       "Receive Payload",
					Description: "Connects to a sender using their Wormhole code and receives a file, directory, or text message with full cryptographic verification.",
					Command:     "wormhole receive [options] <code>",
					Options: []menu.OptionDoc{
						{Flag: "-o, --output-file", Description: "Destination output filename or directory"},
						{Flag: "-r, --resume", Description: "Resume interrupted transfer from existing partial file"},
						{Flag: "-y, --accept-file", Description: "Automatically accept transfer without confirmation prompt"},
					},
					HowToUse: "1. Enter the Wormhole code provided by sender.\n2. Optionally specify output path and resume flag.\n3. File downloads securely.",
					Examples: []string{
						"wormhole receive 7-guitarist-revenge",
						"wormhole receive -r 7-guitarist-revenge",
						"wormhole receive -o ~/Downloads/ 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "2",
				Title:   "Receive to Clipboard",
				Summary: "Receive text straight into system clipboard",
				Action:  actionReceiveClipboard,
				Help: menu.HelpDoc{
					Title:       "Receive to Clipboard",
					Description: "Connects to peer and writes incoming text directly into your system clipboard, ready to paste with Ctrl+V / Cmd+V.",
					Command:     "wormhole clip receive <code>",
					Options: []menu.OptionDoc{
						{Flag: "<code>", Description: "Wormhole code from sender"},
					},
					HowToUse: "1. Enter the code from the sender.\n2. Text is placed immediately on your clipboard!",
					Examples: []string{
						"wormhole clip receive 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "3",
				Title:   "Connect to TCP Tunnel",
				Summary: "Forward remote port to a local listener port",
				Action:  actionConnectTunnel,
				Help: menu.HelpDoc{
					Title:       "Connect to TCP Tunnel",
					Description: "Binds a local port (e.g. 8080) and tunnels all connections to the remote host's exposed port across the encrypted Wormhole connection.",
					Command:     "wormhole tunnel --listen <local-port> <code>",
					Options: []menu.OptionDoc{
						{Flag: "--listen <port>", Description: "Local port to bind and listen on"},
						{Flag: "<code>", Description: "Wormhole code from host"},
					},
					HowToUse: "1. Enter host's wormhole code.\n2. Enter local port to bind.\n3. Connect via localhost:<port> to reach remote host!",
					Examples: []string{
						"wormhole tunnel --listen 8080 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "4",
				Title:   "Connect to Ephemeral SSH",
				Summary: "Open remote SSH shell through Wormhole tunnel",
				Action:  actionConnectSSH,
				Help: menu.HelpDoc{
					Title:       "Connect to Ephemeral SSH",
					Description: "Initiates a secure SSH session to a remote host serving 'wormhole ssh --serve' through the encrypted Wormhole tunnel.",
					Command:     "wormhole ssh [user@]<code>",
					Options: []menu.OptionDoc{
						{Flag: "[user@]<code>", Description: "Remote SSH username and Wormhole code"},
					},
					HowToUse: "1. Enter username@code (e.g. user@7-guitarist-revenge).\n2. Standard OpenSSH client connects seamlessly across the tunnel.",
					Examples: []string{
						"wormhole ssh user@7-guitarist-revenge",
						"wormhole ssh 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "b",
				Title:   "← Back",
				Summary: "Return to previous menu",
			},
		},
	}
}

// Submenu: Realtime & Chat
func buildChatMenu() *menu.Menu {
	return &menu.Menu{
		Title:       "Chat & Realtime Menu",
		Description: "Select an encrypted communication mode:",
		Items: []*menu.MenuItem{
			{
				Key:     "1",
				Title:   "Interactive Terminal Chat",
				Summary: "Two-way encrypted live terminal chat",
				Action:  actionStartChat,
				Help: menu.HelpDoc{
					Title:       "Interactive Terminal Chat",
					Description: "Real-time, two-way end-to-end encrypted terminal chat session. Type messages and hit Enter to converse with your peer.",
					Command:     "wormhole chat [code]",
					Options: []menu.OptionDoc{
						{Flag: "[code]", Description: "Leave empty to host new chat, or provide code to join"},
						{Flag: "--qr", Description: "Render ASCII QR code for easy mobile sync"},
						{Flag: "-c, --code <code>", Description: "Predefined custom code"},
					},
					HowToUse: "1. Run with blank code to generate a new session.\n2. Share code with friend.\n3. Friend runs: wormhole chat <code>.\n4. Type messages live!",
					Examples: []string{
						"wormhole chat",
						"wormhole chat --qr",
						"wormhole chat 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "2",
				Title:   "One-Way Listen Stream",
				Summary: "Stream incoming messages directly to stdout",
				Action:  actionStartListen,
				Help: menu.HelpDoc{
					Title:       "One-Way Listen Stream",
					Description: "Runs in receive-only mode. Incoming messages are streamed directly to stdout, ideal for notifications, logging, or pipeline scripts.",
					Command:     "wormhole listen [options] [code]",
					Options: []menu.OptionDoc{
						{Flag: "-s, --silent", Description: "Output only raw text, suppressing headers and prompts"},
						{Flag: "[code]", Description: "Code to listen on (optional)"},
					},
					HowToUse: "1. Start listener (optionally with --silent).\n2. Remote peer sends messages.\n3. Output streams directly to your terminal or piped command.",
					Examples: []string{
						"wormhole listen",
						"wormhole listen --silent 7-guitarist-revenge",
					},
				},
			},
			{
				Key:     "b",
				Title:   "← Back",
				Summary: "Return to previous menu",
			},
		},
	}
}

// Submenu: Relay Server
func buildRelayMenu() *menu.Menu {
	return &menu.Menu{
		Title:       "Relay Server Menu",
		Description: "Select standalone relay configuration:",
		Items: []*menu.MenuItem{
			{
				Key:     "1",
				Title:   "Start Default Relay Server",
				Summary: "Run on ports 4000 (WebSocket) and 4001 (Transit)",
				Action:  actionStartDefaultRelay,
				Help: menu.HelpDoc{
					Title:       "Start Default Relay Server",
					Description: "Starts an embedded WebSocket Rendezvous mailbox server on port 4000 and TCP Transit helper on port 4001.",
					Command:     "wormhole relay --ws-port 4000 --transit-port 4001",
					HowToUse:    "Launches the server immediately. Clients can connect using your IP/hostname.",
					Examples: []string{
						"wormhole relay",
					},
				},
			},
			{
				Key:     "2",
				Title:   "Configure Custom Relay Server",
				Summary: "Customize host address and listening ports",
				Action:  actionStartCustomRelay,
				Help: menu.HelpDoc{
					Title:       "Custom Relay Server",
					Description: "Allows configuring the listening interface (e.g. 127.0.0.1 or 0.0.0.0) and custom ports for WebSocket and Transit helper.",
					Command:     "wormhole relay --host <addr> --ws-port <port> --transit-port <port>",
					HowToUse:    "Prompt wizard allows specifying custom host and port configurations.",
					Examples: []string{
						"wormhole relay --host 127.0.0.1 --ws-port 8000 --transit-port 8001",
					},
				},
			},
			{
				Key:     "b",
				Title:   "← Back",
				Summary: "Return to previous menu",
			},
		},
	}
}

// Action Handlers
func actionSendFile(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "File path to send", Description: "Path to the local file to transfer", Required: true},
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal for mobile scanning", IsBool: true, DefaultValue: "n"},
		{Prompt: "Predefined custom code", Description: "Optional fixed code (leave blank for auto-generated code)"},
		{Prompt: "Zero-mode (-0)?", Description: "Use channel 0- (automated transfer, zero security)", IsBool: true, DefaultValue: "n"},
	}

	values, err := m.PromptFields("Configure: Send File", fields)
	if err != nil {
		return err
	}

	path := values["File path to send"]
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("file error: %w", err)
	}

	var args []string
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if values["Zero-mode (-0)?"] == "true" {
		args = append(args, "-0")
	} else if code := values["Predefined custom code"]; code != "" {
		args = append(args, "-c", code)
	}
	args = append(args, path)

	return executeWizardCommand(ctx, m, "send", args)
}

func actionSendDirectory(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Directory path to send", Description: "Path to the local directory to compress and transfer", Required: true},
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal", IsBool: true, DefaultValue: "n"},
		{Prompt: "Predefined custom code", Description: "Optional fixed code (leave blank for auto-generated code)"},
		{Prompt: "Zero-mode (-0)?", Description: "Use channel 0-", IsBool: true, DefaultValue: "n"},
	}

	values, err := m.PromptFields("Configure: Send Directory", fields)
	if err != nil {
		return err
	}

	dir := values["Directory path to send"]
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("directory error: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is a file, not a directory (use 'Send File' instead)", dir)
	}

	var args []string
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if values["Zero-mode (-0)?"] == "true" {
		args = append(args, "-0")
	} else if code := values["Predefined custom code"]; code != "" {
		args = append(args, "-c", code)
	}
	args = append(args, dir)

	return executeWizardCommand(ctx, m, "send", args)
}

func actionSendText(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Text message to send", Description: "Secret text string or note to transmit", Required: true},
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal", IsBool: true, DefaultValue: "n"},
		{Prompt: "Predefined custom code", Description: "Optional fixed code (leave blank for auto-generated code)"},
	}

	values, err := m.PromptFields("Configure: Send Text Message", fields)
	if err != nil {
		return err
	}

	text := values["Text message to send"]
	var args []string
	args = append(args, "--text", text)
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if code := values["Predefined custom code"]; code != "" {
		args = append(args, "-c", code)
	}

	return executeWizardCommand(ctx, m, "send", args)
}

func actionSendClipboard(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal", IsBool: true, DefaultValue: "n"},
		{Prompt: "Predefined custom code", Description: "Optional fixed code (leave blank for auto-generated code)"},
	}

	values, err := m.PromptFields("Configure: Send Clipboard", fields)
	if err != nil {
		return err
	}

	var args []string
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if code := values["Predefined custom code"]; code != "" {
		args = append(args, "-c", code)
	}

	return executeWizardCommand(ctx, m, "clip", args)
}

func actionHostTunnel(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Local target port to expose", Description: "e.g. 8080 (web server) or 5432 (database)", Required: true},
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal", IsBool: true, DefaultValue: "n"},
		{Prompt: "Predefined custom code", Description: "Optional fixed code (leave blank for auto-generated code)"},
	}

	values, err := m.PromptFields("Configure: Host TCP Tunnel", fields)
	if err != nil {
		return err
	}

	port := values["Local target port to expose"]
	var args []string
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if code := values["Predefined custom code"]; code != "" {
		args = append(args, "-c", code)
	}
	args = append(args, port)

	return executeWizardCommand(ctx, m, "tunnel", args)
}

func actionHostSSH(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal", IsBool: true, DefaultValue: "n"},
		{Prompt: "Predefined custom code", Description: "Optional fixed code (leave blank for auto-generated code)"},
	}

	values, err := m.PromptFields("Configure: Host Ephemeral SSH", fields)
	if err != nil {
		return err
	}

	args := []string{"--serve"}
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if code := values["Predefined custom code"]; code != "" {
		args = append(args, "-c", code)
	}

	return executeWizardCommand(ctx, m, "ssh", args)
}

func actionReceivePayload(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Wormhole code", Description: "Code from sender (e.g. 7-guitarist-revenge or 0-)", Required: true},
		{Prompt: "Output filename or directory", Description: "Optional custom destination path (leave blank for default)"},
		{Prompt: "Resume partial download?", Description: "Resume interrupted transfer if partial file exists (-r)", IsBool: true, DefaultValue: "n"},
		{Prompt: "Auto-accept transfer?", Description: "Accept file without interactive prompt (-y)", IsBool: true, DefaultValue: "y"},
	}

	values, err := m.PromptFields("Configure: Receive Payload", fields)
	if err != nil {
		return err
	}

	code := values["Wormhole code"]
	var args []string
	if values["Resume partial download?"] == "true" {
		args = append(args, "-r")
	}
	if values["Auto-accept transfer?"] == "true" {
		args = append(args, "-y")
	}
	if out := values["Output filename or directory"]; out != "" {
		args = append(args, "-o", out)
	}
	args = append(args, code)

	return executeWizardCommand(ctx, m, "receive", args)
}

func actionReceiveClipboard(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Wormhole code", Description: "Code from sender (e.g. 7-guitarist-revenge)", Required: true},
	}

	values, err := m.PromptFields("Configure: Receive to Clipboard", fields)
	if err != nil {
		return err
	}

	code := values["Wormhole code"]
	args := []string{"receive", code}

	return executeWizardCommand(ctx, m, "clip", args)
}

func actionConnectTunnel(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Wormhole code", Description: "Code from tunnel host (e.g. 7-guitarist-revenge)", Required: true},
		{Prompt: "Local listening port", Description: "Local port to bind (e.g. 8080)", Required: true, DefaultValue: "8080"},
	}

	values, err := m.PromptFields("Configure: Connect to TCP Tunnel", fields)
	if err != nil {
		return err
	}

	code := values["Wormhole code"]
	port := values["Local listening port"]
	args := []string{"--listen", port, code}

	return executeWizardCommand(ctx, m, "tunnel", args)
}

func actionConnectSSH(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Target SSH connection", Description: "Format: [user@]<code> (e.g. user@7-guitarist-revenge)", Required: true},
	}

	values, err := m.PromptFields("Configure: Connect Ephemeral SSH", fields)
	if err != nil {
		return err
	}

	target := values["Target SSH connection"]
	args := []string{target}

	return executeWizardCommand(ctx, m, "ssh", args)
}

func actionStartChat(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Wormhole code", Description: "Leave blank to host and generate code, or enter peer's code to join"},
		{Prompt: "Display QR code?", Description: "Render ASCII QR code in terminal", IsBool: true, DefaultValue: "n"},
	}

	values, err := m.PromptFields("Configure: Interactive Chat", fields)
	if err != nil {
		return err
	}

	var args []string
	if values["Display QR code?"] == "true" {
		args = append(args, "--qr")
	}
	if code := values["Wormhole code"]; code != "" {
		args = append(args, code)
	}

	return executeWizardCommand(ctx, m, "chat", args)
}

func actionStartListen(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Wormhole code", Description: "Leave blank to generate code or enter peer's code to join"},
		{Prompt: "Silent mode (-s)?", Description: "Output only raw incoming text, suppress banners and prompts", IsBool: true, DefaultValue: "n"},
	}

	values, err := m.PromptFields("Configure: One-Way Listen Stream", fields)
	if err != nil {
		return err
	}

	var args []string
	if values["Silent mode (-s)?"] == "true" {
		args = append(args, "--silent")
	}
	if code := values["Wormhole code"]; code != "" {
		args = append(args, code)
	}

	return executeWizardCommand(ctx, m, "listen", args)
}

func actionStartDefaultRelay(ctx context.Context, m *menu.MenuController) error {
	args := []string{"--ws-port", "4000", "--transit-port", "4001"}
	return executeWizardCommand(ctx, m, "relay", args)
}

func actionStartCustomRelay(ctx context.Context, m *menu.MenuController) error {
	fields := []menu.FieldConfig{
		{Prompt: "Host listen address", Description: "Interface address to bind (e.g. 0.0.0.0 or 127.0.0.1)", DefaultValue: "0.0.0.0"},
		{Prompt: "Mailbox WebSocket port", Description: "TCP port for WebSocket rendezvous", DefaultValue: "4000"},
		{Prompt: "Transit Helper TCP port", Description: "TCP port for transit data relay", DefaultValue: "4001"},
	}

	values, err := m.PromptFields("Configure: Standalone Relay Server", fields)
	if err != nil {
		return err
	}

	args := []string{
		"--host", values["Host listen address"],
		"--ws-port", values["Mailbox WebSocket port"],
		"--transit-port", values["Transit Helper TCP port"],
	}

	return executeWizardCommand(ctx, m, "relay", args)
}

// executeWizardCommand displays confirmation dialog and executes the selected wormhole subcommand
func executeWizardCommand(ctx context.Context, m *menu.MenuController, subcmd string, args []string) error {
	fullCmd := fmt.Sprintf("wormhole %s %s", subcmd, strings.Join(args, " "))
	fullCmd = strings.TrimSpace(fullCmd)

	copiedMsg := ""
	buf := make([]byte, 16)

	for {
		fmt.Print(menu.AnsiClearScreen)
		fmt.Printf("%s%s╔════════════════════════════════════════════════════════════════════════════╗%s\r\n", menu.AnsiBold, menu.AnsiGreen, menu.AnsiReset)
		fmt.Printf("%s%s║  READY TO EXECUTE                                                          ║%s\r\n", menu.AnsiBold, menu.AnsiGreen, menu.AnsiReset)
		fmt.Printf("%s%s╚════════════════════════════════════════════════════════════════════════════╝%s\r\n\r\n", menu.AnsiBold, menu.AnsiGreen, menu.AnsiReset)

		fmt.Printf("%sConfigured Command:%s\r\n", menu.AnsiBold+menu.AnsiYellow, menu.AnsiReset)
		fmt.Printf("  %s%s%s\r\n\r\n", menu.AnsiBold+menu.AnsiWhite, fullCmd, menu.AnsiReset)

		if copiedMsg != "" {
			fmt.Printf("  %s%s%s\r\n\r\n", menu.AnsiGreen+menu.AnsiBold, copiedMsg, menu.AnsiReset)
		}

		fmt.Printf("%sActions:%s\r\n", menu.AnsiBold, menu.AnsiReset)
		fmt.Printf("  %s[Enter]%s or %s[r]%s   Run command now\r\n", menu.AnsiBold+menu.AnsiGreen, menu.AnsiReset, menu.AnsiBold+menu.AnsiGreen, menu.AnsiReset)
		fmt.Printf("  %s[c]%s             Copy CLI command to clipboard\r\n", menu.AnsiBold+menu.AnsiCyan, menu.AnsiReset)
		fmt.Printf("  %s[q]%s or %s[Esc]%s   Cancel and return to menu\r\n\r\n", menu.AnsiBold, menu.AnsiReset, menu.AnsiBold, menu.AnsiReset)
		fmt.Print(menu.AnsiDim + "Select an action by pressing a key: " + menu.AnsiReset)

		n, err := os.Stdin.Read(buf)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}

		key := buf[0]
		switch key {
		case '\r', '\n', 'r', 'R':
			return m.PauseAndRun(func() error {
				fmt.Printf("%s%s==> Executing: %s%s\r\n\r\n", menu.AnsiBold, menu.AnsiCyan, fullCmd, menu.AnsiReset)
				return dispatchCommand(ctx, subcmd, args)
			})
		case 'c', 'C':
			if err := clip.Write(fullCmd); err != nil {
				copiedMsg = fmt.Sprintf("Failed to copy to clipboard: %v", err)
			} else {
				copiedMsg = "✓ Command copied to clipboard!"
			}
		case 'q', 'Q', 27: // Esc or q
			return nil
		case 3: // Ctrl+C
			return errors.New("cancelled")
		}
	}
}

// dispatchCommand dispatches to the internal wormhole runners
func dispatchCommand(ctx context.Context, subcmd string, args []string) error {
	switch subcmd {
	case "send":
		return runSend(ctx, args)
	case "receive", "rx":
		return runReceive(ctx, args)
	case "chat":
		return runChat(ctx, args)
	case "listen":
		return runChat(ctx, append([]string{"--listen"}, args...))
	case "tunnel":
		return runTunnel(ctx, args)
	case "clip":
		return runClip(ctx, args)
	case "ssh":
		return runSSH(ctx, args)
	case "relay":
		return runRelay(ctx, args)
	default:
		return fmt.Errorf("unknown subcommand: %s", subcmd)
	}
}
