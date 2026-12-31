# WhereIsIt 2.1

## Mobile view

- A 3-dash button to the left of search opens the library panel.
- All volumes, Refresh and Settings sit on a second row under search.
- The file list shows names only, and long names wrap onto more lines.
- "Show details" brings back the other columns, and your choice is remembered.
- The panel closes when you tap outside it, pick a volume or folder, or start a new scan.
- Buttons in the panel that only appeared on hover are now always visible.

## Fixes

- The search clear (✕) button now stays hidden when the box is empty.

# WhereIsIt v2.0

## Store each path once (smaller catalogue)

- **New switch:** a tick box in Settings → Library stores each folder path only once instead of once per file, which makes the catalogue smaller.
- **Takes effect straight away:** it asks you to confirm, saves a backup, then converts the catalogue. Keep WhereIsIt open until it finishes.
- **Trade-off:** sorting by path may be slower.

## Clean up and shrink database

- **New maintenance tool:** *Clean up and shrink database*, in Settings → Library.
- **What it does:** saves a backup, removes excluded items without a rescan, checks the database and shrinks it.
- **Safe:** only the catalogue is changed; nothing on your drives is touched.

## Database size

- The size of the database is shown at the bottom of the left pane and in Settings → Library.

## Refresh button

- **In the toolbar:** reloads the library and file list. It doesn't rescan your drives.

## Directory tree

- **Fixed:** the directory tree no longer mislabels folders that contain files as "Empty folder".
- **Empty folder:** an arrow is shown; expanding it reveals "Empty folder".
- **Last folder with files:** no arrow is shown, but clicking the name still opens its files.
- **Folder with subfolders:** an arrow is shown.
- Clicking a folder name or a file's folder path still opens that folder.

## Library groups

- **Rearrange groups:** drag a group by its header and drop it on another group to move it there. "Ungrouped" stays where it is.
- **One group:** click the arrow at the left of its header, or its name, to hide or show what's inside.
- **All groups:** use *Collapse all* above the first group. Once everything is collapsed, it changes to *Expand all*.
- **Remembered:** collapsed groups stay collapsed the next time you open the app.
- **Clipped letters:** group names now have more line height, which applies to every group header, including Ungrouped.

## List columns

- **Rearrange:** drag a column heading onto another heading to move it. The order is saved.
- **Folder path:** now has a ↕ icon, so you can click it to sort by path.
- **Resize:** drag the handle at the right edge of a column heading (Name, Volume, Folder path, Modified date, Size). Widths are remembered; double-click a handle to reset all widths.
- **Reset columns button:** above the list, next to the file count. Restores the original order and widths, clears the saved ones, and scrolls the list back to the left.
- **Default widths:** Size is now the last column, after Modified date. Both Size and Modified date are only as wide as their text or heading by default.
- **File details:** click a file's row to see its full name, volume, folder path, full path, size and modified date in a pop-up inside the app. There's also a *Copy full path* button; press **Esc** or **Close** to shut it.
- **All resize handles:** three small grey dots that turn blue on hover, on both the column headings and the left pane divider.

## Resizing

- **Left pane:** drag the divider between the panes to resize; widening the left pane makes the main panel smaller. Minimum **220 px**; it stops growing when about 600 px remain. Double-click the divider to restore the original width. The width is saved between sessions. If the file table no longer fits, scroll it sideways.

## Scanning

- **Stop button:** there's now a Stop button for scans, beside the scan progress text ("Scanning… files checked").
- **When you stop a scan:**
  - **Kept:** the files checked so far stay searchable, and the volume's file count and size update to match.
  - **Not removed:** the post-scan cleanup is skipped, so records for parts of the drive not yet reached aren't deleted.
  - **Finishing later:** rescan the volume. It walks the drive from the start again, but doesn't add the same files twice.
  - **Exception:** if the drive letter or scan folder has changed since the last scan, stopping the rescan can leave old and new entries side by side. A completed rescan clears the old ones.
- **Excluding folders:** there's now a tick box next to each folder in the picker, for both *Scan New Drive / Folder* and *Rescan*. A ticked folder and everything inside it is skipped.
  - Ticks are remembered for each volume. They show again on rescan, even if the drive letter has changed, and are included in database backups.
  - Excluding something already indexed removes it from the catalogue at the next completed rescan. Your files on the drive aren't touched.
  - You can tick folders at any depth. Open a folder, tick what you want, then use **Parent folder** to get back before pressing *Index*.
  - Scanning an already catalogued drive through "Scan New Drive" keeps its saved exclusions and adds any new ticks. To remove one, use *Rescan* and untick it.
- **Default exclusions:** your list is now the default set of exclusions: `$RECYCLE.BIN`, `.trash`, `bin`, `desktop.ini`, `dev`, `proc`, `sys` and `System Volume Information`. Only `.trash` and `desktop.ini` needed adding to the earlier list.
  - Already indexed items are removed from the catalogue on the next completed rescan. Nothing on your drives is deleted.
  - Existing catalogues pick up the new defaults the next time the app starts.
- **Files as well as folders:** rules with a dot in the name now skip matching files too, so `desktop.ini` works. Plain names like `bin` or `sys` still only skip folders.

## Concurrent scanning

- The picker has a new **Folders read at once** setting (1, 2, 4, 8 or 16). It starts at 2, and the app remembers your choice in that browser.

## Settings

- **Buttons:** in the Settings window, the *Buy me a coffee* and *Docker* buttons now each take half the width, with a small gap between them.
- **Low memory mode:** new tick box in the Library section. Takes effect straight away, with no restart needed. To release memory already in use, or to compare peak figures in the log, restart the app. Saved in the catalogue, so it stays on after a restart. It applies to everyone using that server.
  - The startup options still work, but only until you first use the tick box. After that, your Settings choice wins over `-low-memory` and `LOW_MEMORY`.

## HTTP warning

- The plain HTTP warning in Settings is now split onto separate lines.
- The similar warning on the sign-in page is split the same way and says "Your password is sent unencrypted."

## General

- **Scrollbars:** darker so they blend into the background. They still lighten a little when you hover over or drag them.

## Typo-tolerant search

- **When it triggers:** if a search finds nothing as typed, it tries close spellings and shows "(close matches)" beside the file count.
- **No rescan:** none needed.
- **Examples:** "holidy" and "hoilday" find "Holiday", and "invioce pdf" finds invoice.pdf.
- **Limits:** chosen to keep it quick and avoid odd matches:
  - **Short words and numbers:** aren't corrected. Words need at least 4 letters, so "pfd" won't find "pdf", and "2023" won't match "2024".
  - **Typos allowed:** one in words of 4–7 letters, two in longer ones.
  - **The start matters:** it only compares words beginning with your first or second letter, so a wrong or missing first letter may not be caught.
  - **Only on zero results:** if your typo happens to match some other file, you won't see close matches.

## Drive health details

- **Under the file count:** each volume in the library now shows when it was last scanned, its free space and an age warning.
- **Last scanned:** the date of the last completed scan. A scan you stop doesn't count.
- **Free space:** shown as free space out of the drive's total, as it was at that scan.
- **Age warning:** an amber "Over 6 months old" line appears once the last scan is older than 6 months.
- **Already catalogued:** volumes you've already catalogued show their scan date straight away, but say "Rescan" to record free space until you next complete a scan.
- **No complete scan:** a volume with no completed scan shows "No complete scan yet".
- **Hide:** Settings → Appearance now has a *Hide drive health details* tick box. Ticking it hides the scan date, free space and age warning under every volume straight away. The connection dot and file count stay visible, and free space is still recorded when you scan, so unticking brings everything back.
