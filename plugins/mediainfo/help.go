package mediainfo

func (plugin *Plugin) reportHelpText() string {
	return plugin.text("MediaInfo.HelpText",
		"Browse the metadata report with the arrow and Page Up/Down keys.\n\nF4 or To editor opens the report text in f4's editor. Copy copies the full report to the clipboard. About describes this built-in reader. Press Esc to close the report.",
		"Просматривайте отчёт клавишами со стрелками и Page Up/Down.\n\nF4 или «В редактор» открывает текст отчёта в редакторе f4. «Копировать» помещает весь отчёт в буфер обмена. «О программе» показывает сведения о встроенном просмотрщике. Нажмите Esc, чтобы закрыть отчёт.")
}
