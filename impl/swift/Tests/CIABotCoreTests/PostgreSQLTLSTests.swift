import PostgresNIO
import Testing
@testable import CIABotCore

@Test func postgresDNSIdentityRequiresAMatchingDNSAlternativeName() throws {
    // This fixture is parsed only for its names. The CN is localhost and the IP
    // SANs are 127.0.0.1 and ::1, but neither establishes a DNS identity for localhost.
    let pem = """
        -----BEGIN CERTIFICATE-----
        MIIBxDCCAWugAwIBAgIJANun7ppMJjbzMAoGCCqGSM49BAMCMBQxEjAQBgNVBAMM
        CWxvY2FsaG9zdDAeFw0yNjEyMTgxNTAyMDlaFw0yNjEyMTkxNTAyMDlaMBQxEjAQ
        BgNVBAMMCWxvY2FsaG9zdDBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABF5rgtIU
        W7thTdw2zylwvZoCPIUl4BWw6A7bjT/yAElR4VPSOhc27Ke5D366bcN1cmuyru3m
        PKtP8kUB/cuqjTKjgaUwgaIwgZ8GA1UdEQSBlzCBlIIOZGIuZXhhbXBsZS5vcmeC
        ECouZGIuZXhhbXBsZS5jb22CEkV4QWN0LmV4YW1wbGUubmV0LoITKi53aWxkLmV4
        YW1wbGUubmV0LoIWbXVsdGlwbGUuZXhhbXBsZS5uZXQuLoIXKi5pbnZhbGlkLmV4
        YW1wbGUubmV0Li6HBH8AAAGHEAAAAAAAAAAAAAAAAAAAAAEwCgYIKoZIzj0EAwID
        RwAwRAIgb7KKZX29QU1Lsy4B1YdZc/MsJxqNd2QUWXei44eNt60CIEafke6hqJbc
        jmbQMr/UcN0K9lLGNQREhTZR4Ku4agcC
        -----END CERTIFICATE-----
        """
    let certificate = try NIOSSLCertificate(bytes: Array(pem.utf8), format: .pem)
    for host in ["db.example.org", "DB.Example.ORG.", "primary.db.example.com",
                 "exact.example.net", "EXACT.example.net.", "primary.wild.example.net", "primary.WILD.example.net."] {
        #expect(PostgreSQLTLS.matchesDNS(host: host, certificate: certificate))
    }
    for host in ["localhost", "127.0.0.1", "::1", "db.example.com", ".db.example.com",
                 "a.b.db.example.com", "db.example.org.invalid", "exact.example.net..",
                 "wild.example.net.", "a.b.wild.example.net.", "primary.wild.example.net..",
                 "multiple.example.net", "primary.invalid.example.net"] {
        #expect(!PostgreSQLTLS.matchesDNS(host: host, certificate: certificate))
    }
}
