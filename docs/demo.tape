# Charmbracelet VHS tape for recording the rex-bots hero demo GIF.
# Usage:
#   brew install vhs
#   vhs docs/demo.tape
#
# Prerequisites:
#   - `rex-bots` binary in PATH
#   - Isolated demo runtime home (set REX_BOTS_HOME to a seeded demo directory
#     with sample Spaces and a pending Needs You item so zero personal data appears).

Output docs/assets/demo.gif

Require rex-bots

Set Shell "bash"
Set FontSize 15
Set Width 1200
Set Height 680
Set Padding 20
Set Framerate 30
Set TypingSpeed 45ms
Set Theme "Catppuccin Mocha"

# Clean prompt with no personal username or hostname
Hide
Type 'export PS1="$ "'
Enter
Type 'clear'
Enter
Show

# 1. Environment & Rex integration health check (~4s)
Type "rex-bots doctor"
Enter
Sleep 3.5s

# 2. Launch the L2 Bubble Tea dashboard (~4s)
Type "rex-bots ui"
Enter
Sleep 2.5s

# 3. Navigate to a pending Needs You item and approve in one keystroke (~4s)
Type "j"
Sleep 700ms
Type "a"
Sleep 2.5s

# 4. Open the single-source declarative keymap help overlay (~4s)
Type "?"
Sleep 3s

# 5. Close help overlay and exit cleanly (~2s)
Escape
Sleep 800ms
Type "q"
Sleep 800ms
