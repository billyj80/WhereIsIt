# WhereIsIt

![WhereIsIt dashboard](https://raw.githubusercontent.com/billyj80/WhereIsIt/main/dashboard.png)

A lightweight offline file catalogue. The scanner records file metadata only; it never copies, moves, or modifies source files.

## Build on Windows (native desktop app)

The Windows build opens WhereIsIt in its own desktop window (WebView2), rather than
opening a browser. The normal application console is hidden; use **Settings → Library → Logs**
to open the separate log window.

### 1. Install the prerequisites

1. Install **Go 1.25 or newer**: <https://go.dev/dl/>.
2. Install the **Microsoft Edge WebView2 Runtime** if it is not already installed:
   <https://developer.microsoft.com/microsoft-edge/webview2/>.
3. Install **MSYS2**: <https://www.msys2.org/>. The default installation folder
   `C:\msys64` is recommended. WhereIsIt uses CGO, so a C compiler is required.

### 2. Install GCC (MinGW-w64)

Open the **MSYS2 UCRT64** terminal from the Start menu and run:

```bash
pacman -Syu
```

If MSYS2 asks you to close the terminal, close it, reopen **MSYS2 UCRT64**, and
run the update command again if needed. Then install the compiler:

```bash
pacman -S --needed mingw-w64-ucrt-x86_64-gcc mingw-w64-ucrt-x86_64-binutils
```

Add this directory to the Windows **Path** environment variable:

```text
C:\msys64\ucrt64\bin
```

Close and reopen PowerShell after changing Path. Confirm that the compiler and resource compiler are found:

```powershell
go version
gcc --version
windres --version
```

If `gcc` is not recognised, check that the directory above is in Path and restart
PowerShell.

### 3. Download the project dependencies

Open PowerShell in the folder containing `go.mod` (the `WhereIsIt` project folder):

```powershell
cd C:\WhereIsIt

go get github.com/webview/webview_go@master
go mod tidy
```

The WebView dependency is fetched from its Go module repository. Run these commands
again when updating the dependency or after changing the Go module files.

### 4. Compile the Windows executable

In the same PowerShell window, first compile the Windows icon resource, then build the app:

```powershell
windres .\diskindex.rc -O coff -o .\resource_windows_amd64.syso
$env:CGO_ENABLED = "1"
$env:GOOS = "windows"
$env:GOARCH = "amd64"
go build -trimpath -ldflags="-s -w -H=windowsgui" -o whereisit.exe .
```

When the build succeeds, `whereisit.exe` is created in the current project folder.
The `-H=windowsgui` linker option suppresses the extra console window when the app
starts. It does not disable the separate Logs window inside WhereIsIt.

### 5. Run WhereIsIt

```powershell
.\whereisit.exe --port 8080 --db .\data\catalog.db
```

Keep the `data` folder alongside the executable (or use the `--db` option to choose
another database path). The first launch may prompt for Windows Firewall permission
for local network access; allow access only on the network profiles you intend to use.

### Troubleshooting

- **`cgo: C compiler "gcc" not found`**: install the UCRT64 GCC package in step 2,
  add `C:\msys64\ucrt64\bin` to Windows Path, and reopen PowerShell.
- **The app still shows the default Windows icon**: run the `windres` command in step 4 before building. The generated `resource_windows_amd64.syso` file embeds `assets\diskindex.ico` into the executable.
- **`windres` is not recognised**: install `mingw-w64-ucrt-x86_64-binutils` in MSYS2 UCRT64 and ensure `C:\msys64\ucrt64\bin` is in Path.
- **WebView2 window cannot be created**: install or repair the Microsoft Edge WebView2
  Runtime, then restart WhereIsIt.
- **A normal console window appears**: make sure you built with the exact
  `-ldflags="-s -w -H=windowsgui"` option shown above.


## Docker (Linux / ZimaOS)

The Docker deployment uses Linux paths inside the container. It does not change the
native Windows build or its drive-letter handling.

1. Edit `docker-compose.yml` and set `MEDIA_PATH` to a folder on the ZimaOS host,
   or create a `.env` file beside it containing (use your actual host folder):

   ```dotenv
   MEDIA_PATH=/DATA/Media
   PUID=1000
   PGID=1000
   ```

   `PUID` and `PGID` should match a host user/group that has read and directory-traverse
   permission for the media folders. The container runs the catalogue process with
   those IDs. Its database remains writable in the separate named `whereisit_data`
   volume.

2. Start or update the container:

   ```bash
   docker compose up --build -d
   ```

3. Open `http://<ZimaOS-server>:8080`. Choose **Scan New Drive / Folder** in the Library, browse to
   `/media` (the container-side path), select the folder to index, and start the scan.
   Do not enter the host path in the app; the app can only see paths mounted into Docker.

### Adding more media folders / disks

Add another bind mount under `volumes` in `docker-compose.yml`. Each host folder must
have its own unique container destination, for example:

```yaml
      - "/DATA/Movies:/media/movies:ro"
      - "/DATA/TV:/media/tv:ro"
      - "/mnt/backup:/media/backup:ro"
```

Then apply the change with `docker compose up -d`. The new folders appear in the
folder picker under `/media`. Add each desired folder as a Library volume inside
WhereIsIt. Mounts are read-only so catalogue scans cannot alter or delete your media.

The named `whereisit_data` volume persists the SQLite database, volume definitions,
labels, groups, ordering, and scan settings across container recreation and updates.
Do not run `docker compose down -v` unless you intentionally want to delete that
persistent database volume. Back it up before upgrades or database imports.

For a Windows-hosted Docker deployment, set `MEDIA_PATH` to the Windows host folder
and use a Docker Desktop-compatible bind mount. This does not affect the native
Windows desktop application.

## Deploy on ZimaOS

A ZimaOS-ready Compose file is included as `docker-compose_zimaos.yml`. It uses the
published image from GitHub Container Registry, so ZimaOS does not need to build the
application from source.

### 1. Prepare the host folders

The supplied Compose file stores the catalogue database in
`/DATA/AppData/whereisit/db` and mounts `/DATA/.media` into the container as `/media`.

Create the database folder if it does not already exist:

```bash
mkdir -p /DATA/AppData/whereisit/db
```

Make sure the account configured by `PUID` and `PGID` can write to the database folder
and read the media folders. The supplied defaults are `1000:1000`.

### 2. Set a secure password

Before deploying, edit `docker-compose_zimaos.yml` and replace the example
`WHEREISIT_PASSWORD=password` with a strong, unique password. Keep
`WHEREISIT_USER=admin` or change it to another username if preferred.

The supplied configuration sets `ALLOW_HTTP=false`. If you intend to access WhereIsIt
directly over ordinary HTTP on your local network, review the application's HTTP
security setting before deployment. For HTTPS access, put it behind an HTTPS reverse
proxy configured to send `X-Forwarded-Proto: https`.

### 3. Deploy the Compose file in ZimaOS

1. Open **ZimaOS → App Store → Custom Install** (the wording may vary by ZimaOS version).
2. Choose the option to deploy an application using Docker Compose.
3. Paste or import the contents of `docker-compose_zimaos.yml`.
4. Deploy the application and wait for the container to start.

The Compose file publishes container port `8080` on host port `9090`. Open:

```text
http://<ZimaOS-server-IP>:9090
```

Sign in with the username and password configured in the Compose file.

### 4. Add folders to the WhereIsIt Library

The host folder `/DATA/.media` is available inside the container as `/media`.
In WhereIsIt, choose **Scan New Drive / Folder**, browse under `/media`, select the folder to
catalogue, and start the scan. Use the container path shown in the picker, not the
ZimaOS host path.

To index other locations, add additional bind mounts to the `volumes` section of
`docker-compose_zimaos.yml`, giving each host folder a unique destination under
`/media`, for example:

```yaml
      - source: /DATA/Movies
        target: /media/movies
        type: bind
      - source: /DATA/TV
        target: /media/tv
        type: bind
```

Then redeploy the application. The new locations will be available in the folder
picker. The supplied `/DATA/.media:/media` bind mount is read-write; if the catalogue
only needs to scan files, consider making media mounts read-only by adding
`read_only: true` to each mount (or using the equivalent read-only bind syntax).

### 5. Persistent data and updates

The database is stored on the host at `/DATA/AppData/whereisit/db`, so it remains
available when the container is recreated or the image is updated. Back up this folder
regularly, preferably while WhereIsIt is stopped.

The image is `ghcr.io/billyj80/whereisit:latest`. To update, redeploy the Compose
application after pulling the latest image. Do not delete the database folder when
removing or reinstalling the container if you want to keep your catalogue.

## Notes

- In Docker and on non-Windows systems, WhereIsIt continues to use the browser interface. The native Windows desktop window is used only by Windows builds.
- The separate Logs window displays recent application and request logs and refreshes automatically.
- Add mounts in `docker-compose.yml` for each host folder or drive you want to index.
- The database is local to the WhereIsIt process. Back it up by stopping the container and copying the Docker volume.
- FTS5 availability is checked implicitly by creating the FTS virtual table at startup.


## What's new

**2.1:** a mobile view, and the search clear (✕) button now stays hidden while the box is empty.

## Mobile view (new in 2.1)

At 700px wide or narrower (including a narrowed desktop window):

- The 3-dash button to the left of search opens the library panel. Tap outside it, choose a volume or folder, or start a new scan to close it.
- All volumes, Refresh and Settings sit on a second row under search.
- The list shows file names only. **Show details** brings back the other columns, and the choice is remembered.

**2.0:** smaller catalogues, database clean-up, scan control and folder exclusions, typo-tolerant search, drive health details, and more flexible lists and panes. Details are below.

## Scanning

- **Stop** ends a scan and keeps the files checked so far searchable. Rescan later to finish. If the drive letter or scan folder changed since the last scan, old and new entries can appear side by side until a rescan completes.
- Tick folders in the picker to exclude them. Ticks are remembered for each volume and included in backups.
- Default exclusions: `$RECYCLE.BIN`, `.trash`, `bin`, `desktop.ini`, `dev`, `proc`, `sys` and `System Volume Information`. Rules containing a dot also skip matching files.
- Excluded items already catalogued are removed at the next completed rescan. Files on your drives are not touched.
- **Folders read at once** (1, 2, 4, 8 or 16; default 2) controls how many folders are scanned concurrently.

## Search

If a search finds nothing as typed, close spellings are tried and **(close matches)** appears beside the file count. Words need at least 4 letters, numbers are not corrected, one typo is allowed in words of 4–7 letters and two in longer ones, and the first letter matters.

## Lists and panes

- Drag column headings to reorder them, drag their right edges to resize them, and use **Reset columns** to restore the defaults.
- Click a file row for its details and **Copy full path**.
- Drag the divider to resize the left pane; double-click it to reset.
- The Refresh button reloads the library and file list. It does not rescan drives.

## Drive health

Each volume shows its last completed scan, free space at that scan, and an amber warning after 6 months. Older volumes need a rescan to record free space. Hide these with **Settings → Appearance → Hide drive health details**.

## Database size and maintenance

In **Settings → Library** (the size also shows at the bottom of the left pane):

- **Clean up and shrink database** saves a backup, removes excluded items without a rescan, checks the database and shrinks it.
- **Store each path once** saves a backup, then converts the catalogue straight away to make it smaller. Sorting by path may be slower.
- **Low memory mode** uses a smaller database cache; browsing and searching may be slower. It applies immediately and to all users. Once used, it overrides `-low-memory` and `LOW_MEMORY`.

## WhereIsIt-style folder catalogue

WhereIsIt stores folders separately from files. Scans now catalogue directory entries
(including empty folders), so the folder tree and file names/details remain browsable
from the SQLite database after the original drive is disconnected. File paths are
stored as catalogue paths; they are not promises that the source drive is currently
mounted. Rescan a volume when it is connected again to refresh its contents.

## Volume names

Use the pencil icon beside a volume in the sidebar to change its display name.
Renaming changes only the catalogue label in SQLite; it does not rename the
folder or drive on disk and does not change stored file paths. The new label
is retained across restarts and rescans.

### Rearranging Library volumes

You can change the order of drives and folders shown under **LIBRARY** by dragging a volume row and dropping it above or below another volume. The order is saved in the local catalogue database and is kept after restarting WhereIsIt. Use the small grip icon beside each volume to identify the drag area.

## Library groups

Volumes can be organized into custom groups in the Library (for example **CD**, **HDD**, and **SSD**). Use the folder-plus button beside the LIBRARY heading to create a group. Rename or delete groups with the controls shown on each group heading. Drag a volume onto a group to move it, or drag it onto another volume to reorder it. Drag a group header onto another group to rearrange groups ("Ungrouped" stays in place). Click a header to collapse it, or use **Collapse all** / **Expand all**; the state is remembered. Deleting a group keeps its volumes and returns them to the ungrouped section. Group membership and volume ordering are stored in the SQLite catalogue and survive restarts. Existing catalogues are upgraded automatically when WhereIsIt starts.

## Library icons

You can assign an icon independently to each Library group and volume. Click the small icon beside a group or volume name and choose one of the available types:

- CD
- Hard Drive
- SSD Drive
- Server
- NAS
- Laptop
- Computer
- Cloud

Icon choices are saved in the catalogue database and remain in place after restarting WhereIsIt. Existing catalogues are upgraded automatically; existing groups and indexed volume data are preserved. New groups use the folder icon by default, and new volumes use the Hard Drive icon.

## Database transfer (Windows ↔ Docker)

The live catalogue is stored in a page-compressed SQLite container (Zstandard). On first launch after upgrading, an existing plain `catalog.db` is checkpointed and converted automatically; the original is retained beside it as `catalog.db.pre-compression.bak`. Keep this backup until you have confirmed the upgraded catalogue works. The compressed live database must be accessed through WhereIsIt, not opened directly by a generic SQLite viewer. The app uses WAL mode; the main catalogue remains compressed, while the transient `-wal` file contains pending page images until SQLite checkpoints it.

WhereIsIt includes **Export DB** and **Import DB** in **Settings → Library**. Export creates a portable, gzip-compressed `whereisit-backup.db.gz` SQLite backup containing the indexed catalogue, Library groups, volume settings/order/icons, and scan-exclusion rules. Import replaces those catalogue records in the destination instance; it does not copy the original files being catalogued.

To move a catalogue to Docker:
1. Open the current WhereIsIt instance and choose **Export DB**.
2. Open the Docker-hosted WhereIsIt instance and choose **Import DB**, then select `whereisit-backup.db.gz`. Older uncompressed `.db` backups can still be imported.
3. Refresh the library. If the mounted folders inside Docker use different paths from the original instance, update/re-scan the affected volumes so their paths match the Docker mounts. The database transfer does not move media or other source files.

Search indexes are left out of the backup and rebuilt on import. Versions without gzip support need the file unpacked first, then imported.

Keep a separate copy of the exported backup before importing, because import replaces the destination catalogue.

## Sign-in and security

Docker and other non-Windows builds need `WHEREISIT_PASSWORD` set before starting. `WHEREISIT_USER` defaults to `admin`. The Windows app also runs without a password: it then skips sign-in and accepts connections from this PC only. Set `WHEREISIT_PASSWORD` to reach it from other devices.

**Settings → Security** can block plain HTTP. Open WhereIsIt through an HTTPS reverse proxy that sends `X-Forwarded-Proto: https`, then choose *HTTPS only*. If you get locked out, set `ALLOW_HTTP=true` and restart.

**No login on local network** (off by default) lets devices with private IP addresses skip sign-in, when they use a private IP, a `.local` name or a single-word host name. Proxied visits still sign in, as long as the proxy adds forwarding headers such as `X-Forwarded-For`. Changing security settings always requires signing in. If Docker shows every visitor as an internal address (Docker Desktop, rootless mode), or a proxy or tunnel adds no forwarding headers, leave this off.

Sessions last 8 hours of inactivity and end when the app restarts. Eight failed sign-ins from one address pause sign-in for 15 minutes.
