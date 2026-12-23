package intchecker

import "github.com/unxed/vtui"

func hashListHelpTopic() *vtui.HelpTopic {
	return &vtui.HelpTopic{
		Name:       "IntChecker.HashList",
		StickyRows: 1,
		Lines: []string{
			vtui.Msg("IntChecker.HashListHelpTitle"),
			"",
			vtui.Msg("IntChecker.HashListHelp"),
		},
	}
}
