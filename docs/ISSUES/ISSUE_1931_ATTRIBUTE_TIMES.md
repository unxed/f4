# File attribute time fields

The editable file-time fields use fixed date/time separators and let the caret
move between numeric segments. Typing a digit replaces the digit at the caret;
the separators cannot be overwritten. This keeps the displayed timestamp
structure intact while editing.

Whether a displayed time is editable depends on the platform implementation.
In particular, showing a Windows `Changed` timestamp does not imply that the
operating system can set it; it remains display-only in the current dialog.

Regression coverage belongs with the attribute-dialog tests, including the
module-wide key and command-palette inventories for the custom time editor.
