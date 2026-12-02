# 构建开水音乐 PC 版（Windows），手机 APP 见 build-android.ps1
# 产物：dist\KaiShuiMusic.exe（桌面版，双击运行）、dist\kaishui.exe（服务版，浏览器 / 手机 / 电视访问）
# 依赖：Node.js 20.19+、Go 1.27+（未加入 PATH 时自动尝试 ..\_dependencies\go）
$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    $localGo = Join-Path $PSScriptRoot '..\_dependencies\go\bin'
    if (Test-Path $localGo) { $env:PATH = "$localGo;$env:PATH" } else { throw '未找到 Go，请先安装 https://go.dev/dl/' }
}

$version = (Get-Content VERSION -Raw).Trim()

Write-Host '==> 构建前端' -ForegroundColor Cyan
Push-Location web
if (-not (Test-Path node_modules)) {
    npm install
    if ($LASTEXITCODE) { throw '前端依赖安装失败' }
}
npm run build
if ($LASTEXITCODE) { throw '前端构建失败，停止发布以免嵌入旧页面' }
Pop-Location

Write-Host '==> 构建后端' -ForegroundColor Cyan
Push-Location server
# 修改了 winres/ 下的图标或清单时重新生成资源（需要 go install github.com/tc-hib/go-winres@latest）
$winres = Get-Command go-winres -ErrorAction SilentlyContinue
if (-not $winres) { $winres = Get-Command (Join-Path $PSScriptRoot '..\_dependencies\gobin\go-winres.exe') -ErrorAction SilentlyContinue }
if ($winres) {
    & $winres.Source make --in winres\winres.json --out cmd\kaishui-desktop\rsrc --product-version $version --file-version $version
    if ($LASTEXITCODE) { throw 'Windows 版本资源生成失败' }
}
$versionFlag = "-X github.com/LuckyWDGS/KaiShuiMusic/server/internal/api.Version=$version"
go build -trimpath -ldflags "-s -w -H windowsgui $versionFlag" -o ..\dist\KaiShuiMusic.exe .\cmd\kaishui-desktop
if ($LASTEXITCODE) { throw 'Windows 桌面版构建失败' }
go build -trimpath -ldflags "-s -w $versionFlag" -o ..\dist\kaishui.exe .\cmd\kaishui
if ($LASTEXITCODE) { throw 'Windows 服务版构建失败' }
Pop-Location
Copy-Item -LiteralPath 'dist\KaiShuiMusic.exe' -Destination "dist\KaiShuiMusic-$version.exe" -Force
# 旧交付曾使用 full 文件名，已有这个入口时同步更新，避免继续打开旧播放器。
if (Test-Path -LiteralPath 'dist\KaiShuiMusic-full.exe') {
    Copy-Item -LiteralPath 'dist\KaiShuiMusic.exe' -Destination 'dist\KaiShuiMusic-full.exe' -Force
}

Write-Host '==> 完成：dist\KaiShuiMusic.exe' -ForegroundColor Green
