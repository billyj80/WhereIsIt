cd ..
cd ..
cd C:\where
go mod tidy
$env:CGO_ENABLED = "1"
$env:GOOS = "windows"
$env:GOARCH = "amd64"
go build -trimpath -ldflags="-s -w -H=windowsgui" -o WhereIsIt.exe .