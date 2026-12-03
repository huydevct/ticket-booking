# VHS script for docs/assets/demo.gif — run with `make demo-gif` (needs `make app-up`).
Output docs/assets/demo.gif
Set Shell bash
Set FontSize 15
Set Width 1280
Set Height 560
Set Padding 16
Set TypingSpeed 40ms
Set Theme "Catppuccin Mocha"

Hide
Type "export PS1='$ ' && clear"
Enter
Show
Type "scripts/demo.sh"
Sleep 400ms
Enter
Wait+Screen@60s /Explore more/
Sleep 6s
