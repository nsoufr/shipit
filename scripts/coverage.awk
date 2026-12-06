function fail(message) {
    print message > "/dev/stderr"
    invalid = 1
}

FNR == 1 {
    if ($0 != "mode: atomic") {
        fail(FILENAME ": expected an atomic coverage profile")
    }
    next
}

NF != 3 || $2 !~ /^[0-9]+$/ || $3 !~ /^[0-9]+$/ {
    fail(FILENAME ": invalid coverage record on line " FNR)
    next
}

{
    records[FILENAME]++
    block = $1
    if (!(block in statements)) {
        order[++blocks] = block
        statements[block] = $2
    } else if (statements[block] != $2) {
        fail(block ": conflicting statement counts")
    }
    hits[block] += $3
}

END {
    if (!records[ARGV[1]]) {
        fail("Go test coverage profile contains no blocks")
    }
    if (!records[ARGV[2]]) {
        fail("CLI coverage profile contains no blocks")
    }

    print "mode: atomic"
    for (i = 1; i <= blocks; i++) {
        block = order[i]
        printf "%s %d %.0f\n", block, statements[block], hits[block]
        total += statements[block]
        if (hits[block] == 0 && statements[block] > 0) {
            uncovered += statements[block]
            if (!partial) {
                printf "%s: %d uncovered statements\n", block, statements[block] > "/dev/stderr"
            }
        }
    }
    if (total == 0) {
        fail("Coverage profiles contain no executable statements")
    }
    if (!partial) {
        printf "%d covered, %d uncovered, %d total statements\n", total - uncovered, uncovered, total > "/dev/stderr"
    }
    exit (invalid || !partial && uncovered > 0) ? 1 : 0
}
