# Set each tracked file's modification time from its blob hash, so the Go test cache sees the
# same times in every clone, shallow or full. Times stay between 2001 and 2010 because Go does
# not cache results for files modified in the last few seconds or in the future.
$epoch = [DateTime]::new(1970, 1, 1, 0, 0, 0, [DateTimeKind]::Utc)
(git ls-files --stage -z) -split "`0" | Where-Object { $_ } | ForEach-Object {
    $meta, $file = $_ -split "`t", 2
    $blob = ($meta -split ' ')[1]
    $seconds = 1000000000 + [Convert]::ToInt64($blob.Substring(0, 7), 16)
    (Get-Item -LiteralPath $file -Force).LastWriteTimeUtc = $epoch.AddSeconds($seconds)
}
