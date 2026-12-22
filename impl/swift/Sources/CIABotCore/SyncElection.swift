import Crypto

package enum SyncElection {
    /// The caller snapshots the trusted peers that are present and online at receipt.
    package static func winner(message: UInt64, bot: UInt64, act: Bool, onlinePeers: Set<UInt64>) -> UInt64? {
        var candidates = onlinePeers
        if act { candidates.insert(bot) } else { candidates.remove(bot) }
        return winner(candidates: candidates) { candidate in
            let hash = SHA256.hash(data: Array("\(message):\(candidate)".utf8))
            return hash.prefix(8).reduce(UInt64(0)) { ($0 << 8) | UInt64($1) }
        }
    }

    static func winner(candidates: Set<UInt64>, score: (UInt64) -> UInt64) -> UInt64? {
        candidates.map { (id: $0, score: score($0)) }.max {
            $0.score == $1.score ? $0.id > $1.id : $0.score < $1.score
        }?.id
    }
}
