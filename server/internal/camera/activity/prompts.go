package activity

// Prompts describe each activity in several ways; the model's text
// embeddings of them are averaged. They were chosen with screenshots of
// about fifty applications and three models, so that they suit CLIP-family
// models in general. After a change, every model directory has to be made
// again: LoadModel refuses those made with other descriptions.
var Prompts = map[Activity][]string{
	Gaming: {
		"a screenshot of a video game",
		"a screenshot of a strategy game with a map and units",
		"a racing game or first-person shooter on a computer",
		"a screenshot of a real-time strategy game seen from above",
		"a game world with characters and vehicles",
	},
	Terminal: {
		"a screenshot of a terminal window with command line text",
		"a console showing the output of commands",
		"a terminal emulator window with a command prompt",
	},
	WebBrowsing: {
		"a screenshot of a web browser showing a website",
		"a screenshot of a web browser",
		"a browser window with a search engine page",
		"a website open in Firefox or Chrome",
		"a browser's new tab page",
	},
	SoftwareDevelopment: {
		"a screenshot of a code editor with source code",
		"a programmer's IDE showing program source code",
		"program code being edited by a software developer",
	},
	OfficeProductivity: {
		"a screenshot of a word processor with a text document",
		"a screenshot of office software editing a presentation",
		"a screenshot of a calendar or email application",
		"a screenshot of an Excel spreadsheet",
	},
	VideoPlayback: {
		"a screenshot of a video player playing a movie",
		"a film scene playing in a media player with playback controls",
		"a screenshot of a video streaming website playing a video",
		"a still from a movie playing full screen",
		"a video paused in a media player with a progress bar",
	},
	Messaging: {
		"a screenshot of a chat application with a conversation",
		"a screenshot of a group chat with messages",
		"a screenshot of Slack, Discord or Telegram",
		"a conversation in a messenger with a list of chats",
	},
	Desktop: {
		"a desktop background image with a taskbar and no open windows",
		"a file manager with folder icons",
		"a file browser showing thumbnails of files",
	},
}
