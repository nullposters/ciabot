package enum FacebookLink {
    package static func isShortHost(_ host: String) -> Bool {
        host == "fb.watch" || host == "www.fb.watch"
    }

    package static func isHost(_ host: String) -> Bool {
        switch host {
        case "facebook.com", "www.facebook.com", "m.facebook.com", "mobile.facebook.com",
             "mbasic.facebook.com", "web.facebook.com":
            return true
        default:
            return isShortHost(host)
        }
    }

    package static func matches(host: String, path: String, query: String) -> Bool {
        if isShortHost(host) {
            return path.wholeMatch(of: #/\/[A-Za-z0-9_-]+\/?/#) != nil
        }
        guard isHost(host) else { return false }

        if let reel = path.wholeMatch(of: #/\/reels?\/([A-Za-z0-9_-]+)\/?/#) {
            return !["audio", "create", "explore", "feed", "saved"].contains(reel.1)
        }
        if let share = path.wholeMatch(of: #/\/share\/(?:([rvp])\/)?([A-Za-z0-9_-]+)\/?/#) {
            // A lone /share/r/, /share/v/ or /share/p/ is missing its token.
            return share.1 != nil || !["r", "v", "p"].contains(share.2)
        }
        switch path {
        case "/watch", "/watch/", "/video.php", "/story.php", "/permalink.php":
            guard query.hasPrefix("?") else { return false }
            let story = path == "/story.php" || path == "/permalink.php"
            let key = story ? "story_fbid" : "v"
            let fields = query.dropFirst().split(separator: "&").filter { $0 == key || $0.hasPrefix(key + "=") }
            guard fields.count == 1 else { return false }
            let id = fields[0].dropFirst(key.count + 1)
            return id.wholeMatch(of: #/[0-9]+/#) != nil || (story && id.wholeMatch(of: #/pfbid[A-Za-z0-9]+/#) != nil)
        default:
            break
        }
        // A shared post can land on a personal page or a group.
        if path.wholeMatch(of: #/\/groups\/[A-Za-z0-9][A-Za-z0-9._-]*\/(?:posts|permalink)\/(?:pfbid[A-Za-z0-9]+|[0-9]+)\/?/#) != nil {
            return true
        }
        // Page video permalinks can include the video's title ahead of the numeric ID.
        let pagePost = #/\/([A-Za-z0-9][A-Za-z0-9._-]*)\/(?:videos\/(?:(?:[A-Za-z0-9_-]+|pcb\.[0-9]+)\/)?[0-9]+|posts\/(?:pfbid[A-Za-z0-9]+|[0-9]+))\/?/#
        guard let page = path.wholeMatch(of: pagePost) else { return false }
        return !page.1.lowercased().hasSuffix(".php")
    }
}
