package config

// AllowedOrigins lists the frontends that may call the API with the user's
// cookies. It applies to both CORS and WebSocket connections.
var AllowedOrigins = []string{
	"https://book-finder0908sid.netlify.app",
	"http://localhost:3000",
	"https://commitlens.tech",
	"http://localhost",
}
