package bot

import "github.com/nullposters/ciabot/impl/go/internal/config"

// The names of the bot's own commands (spec section 6), and the same with their slash, for replies
// that name one. Comments call them /cia and /cia-admin, the defaults. The mod command is separate
// because Discord applies default_member_permissions to a whole top-level command, and /cia status
// is for everyone.
//
// setCommandName sets them once, before anything reads them.
var userCommandName, adminCommandName, userCmd, adminCmd = commandNames(config.DefaultCommandName)

func commandNames(name string) (user, admin, userCmd, adminCmd string) {
	user, admin = name, name+"-admin"
	return user, admin, "/" + user, "/" + admin
}

// setCommandName names the commands (config.Config.CommandName).
func setCommandName(name string) {
	userCommandName, adminCommandName, userCmd, adminCmd = commandNames(name)
}
