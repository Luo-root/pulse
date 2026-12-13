# 只在导出的临时副本内应用实验补丁。PowerShell 7.4+、Git、tar 和 Go。
param(
    [string]$Repo = (Join-Path $PSScriptRoot '../../..'),
    [string]$OutputRoot = [IO.Path]::GetTempPath(),
    [ValidateRange(1,100)][int]$Rounds = 6,
    [switch]$Race
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
$env:GOWORK = 'off'
$revision = '45fb7b34ccb9ff776eb8c5243c53c366c70f480a'
$work = (New-Item -ItemType Directory -Path (Join-Path $OutputRoot ("pulse-m1-" + [guid]::NewGuid()))).FullName
$file = Join-Path $work 'samples.csv'
Write-Host "样本目录 $work"
go version
git -C $Repo archive -o "$work/base.tar" $revision
foreach ($variant in 'base','group') {
    $dir = Join-Path $work $variant
    New-Item -ItemType Directory -Path $dir | Out-Null
    tar -xf "$work/base.tar" -C $dir
    if ($variant -eq 'group') {
        # 输出路径可以位于另一仓库下。将补丁限定在候选副本，避免 Git 按父仓路径跳过文件。
        git -C $dir init -q
        git -C $dir apply -p2 --unidiff-zero "$PSScriptRoot/group.patch"
        git -C $dir apply --reverse --check -p2 --unidiff-zero "$PSScriptRoot/group.patch"
        if (!(Select-String -LiteralPath "$dir/internal/engine/execution.go" -SimpleMatch 'func (e *Execution) awaitGroup(' -Quiet)) {
            throw '候选副本缺少按首键聚合等待的实现'
        }
    }
    Copy-Item -LiteralPath "$PSScriptRoot/probe_test.go.txt" -Destination "$dir/internal/engine/m1_probe_test.go"
    go -C $dir test -c -o "$work/$variant.exe" ./internal/engine
    & "$work/$variant.exe" '-test.run=^TestM1(ObserverInterleaving|SkipAndCancel)$' '-test.count=10' '-test.timeout=45s'
    if ($Race) {
        go -C $dir test -race -count=1 -timeout=180s ./internal/engine ./tests
    }
}

'round,variant,shape,size,quota,observer,validate_ns,validate_bytes,run_ns,run_bytes,start_ns,ready_ns,goroutines,stack_bytes,heap_bytes,finish_ns,total_bytes' | Set-Content -LiteralPath $file
function Measure-Pair($shape, $size, $quota, $observer) {
    foreach ($variant in $order) {
        $sample = & "$work/$variant.exe" '-test.run=^TestM1Measure$' '-test.timeout=60s' "-shape=$shape" "-size=$size" "-quota=$quota" "-watch=$observer"
        $line = @($sample | Where-Object { $_ -like 'SAMPLE,*' })
        if ($line.Count -ne 1) { throw "采样失败 $sample" }
        "$round,$variant,$shape,$size,$quota,$observer,$($line[0].Substring(7))" | Add-Content -LiteralPath $file
    }
}
foreach ($round in 1..$Rounds) {
    $order = if ($round % 2) { 'base','group' } else { 'group','base' }
    foreach ($observer in $false,$true) {
        foreach ($quota in 1,4) {
            foreach ($shape in 'publish','cancel') {
                Measure-Pair $shape 10000 $quota $observer
            }
        }
    }
    foreach ($size in 1,10,100,1000,10000) {
        Measure-Pair chain $size 4 $false
        if ($size -ge 1000) {
            Measure-Pair wide $size 4 $false
            Measure-Pair diamond $size 4 $false
        }
    }
    Write-Host "完成 $round / $Rounds"
}
Write-Host "原始数据 $file"
