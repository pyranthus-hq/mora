import Foundation

enum ReviewReceiptError: LocalizedError {
    case unsupportedQueue
    case unsupportedPreview
    case invalidRow

    var errorDescription: String? {
        switch self {
        case .unsupportedQueue: return "Mora returned an unsupported review queue."
        case .unsupportedPreview: return "Mora returned an unsupported review preview."
        case .invalidRow: return "Mora returned an invalid review item."
        }
    }
}

struct ReviewListReceipt: Decodable {
    let schema: String
    let schemaVersion: Int
    let notes: [ReviewRow]
    enum CodingKeys: String, CodingKey { case schema, schemaVersion = "schema_version", notes }

    func validated() throws -> [ReviewRow] {
        guard schema == "mora.review", schemaVersion == 1 else { throw ReviewReceiptError.unsupportedQueue }
        guard notes.allSatisfy(\.isSafe) else { throw ReviewReceiptError.invalidRow }
        return notes
    }
}

struct ReviewRow: Decodable, Identifiable, Equatable {
    let id: String
    let kind: String
    let scope: String
    let type: String
    let title: String
    var summary: String { "\(kind == "saved" ? "Saved, awaiting review" : "Waiting for approval") · \(scope) · \(type)" }
    var isSafe: Bool {
        (kind == "saved" || kind == "held") && !id.hasPrefix("-") &&
            !id.isEmpty && id.unicodeScalars.allSatisfy { CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "._-")).contains($0) }
    }
}

struct ReviewPreviewReceipt: Decodable {
    let schema: String
    let schemaVersion: Int
    let preview: ReviewPreview
    enum CodingKeys: String, CodingKey { case schema, schemaVersion = "schema_version", preview }

    func validated(for row: ReviewRow) throws -> ReviewPreview {
        guard schema == "mora.review.preview", schemaVersion == 1, row.isSafe,
              preview.id == row.id, preview.kind == row.kind else { throw ReviewReceiptError.unsupportedPreview }
        return preview
    }
}

struct ReviewPreview: Decodable, Identifiable {
    struct Detail: Decodable, Identifiable {
        let label: String
        let value: String
        var id: String { label + "\u{0}" + value }
    }
    let id: String
    let kind: String
    let title: String
    let text: String
    let scope: String
    let type: String
    let source: String
    let provenance: String
    let state: String
    let details: [Detail]
    let complete: Bool
    let redacted: Bool
    let truncated: Bool
    let escaped: Bool
    let omittedArguments: Bool
    let canonicalRevision: String
    let displayDigest: String

    enum CodingKeys: String, CodingKey {
        case id, kind, title, text, scope, type, source, provenance, state, details, complete, redacted, truncated, escaped
        case omittedArguments = "omitted_arguments"
        case canonicalRevision = "canonical_revision"
        case displayDigest = "display_digest"
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id); kind = try c.decode(String.self, forKey: .kind)
        title = try c.decode(String.self, forKey: .title); text = try c.decode(String.self, forKey: .text)
        scope = try c.decode(String.self, forKey: .scope); type = try c.decode(String.self, forKey: .type)
        source = try c.decode(String.self, forKey: .source); provenance = try c.decode(String.self, forKey: .provenance)
        state = try c.decode(String.self, forKey: .state); details = try c.decodeIfPresent([Detail].self, forKey: .details) ?? []
        complete = try c.decode(Bool.self, forKey: .complete); redacted = try c.decode(Bool.self, forKey: .redacted)
        truncated = try c.decode(Bool.self, forKey: .truncated); escaped = try c.decode(Bool.self, forKey: .escaped)
        omittedArguments = try c.decode(Bool.self, forKey: .omittedArguments)
        canonicalRevision = try c.decode(String.self, forKey: .canonicalRevision); displayDigest = try c.decode(String.self, forKey: .displayDigest)
    }

    var reviewExplanation: String {
        kind == "saved" ? "This note is already saved as tentative. Keep removes that tentative label without claiming you wrote it; Discard removes the saved note." : "This note is waiting for approval. Keep saves it; Discard rejects the proposal."
    }
    var authorExplanation: String {
        provenance == "authored" ? "Written by an agent · Source: \(source) · Provenance: \(provenance)" : "Source: \(source) · Provenance: \(provenance)"
    }
    var isKeepEligible: Bool { complete && !redacted && !truncated && !escaped && !omittedArguments }
    var incompleteness: [String] {
        var result = [redacted ? "redacted values" : nil, truncated ? "cut text" : nil, escaped ? "escaped control characters" : nil, omittedArguments ? "omitted arguments" : nil].compactMap { $0 }
        if !complete && result.isEmpty { result.append("Mora marked this preview incomplete") }
        return result
    }
}

enum ReviewPresentation {
    static func applied(action: String, kind: String) -> String {
        switch (action, kind) {
        case ("keep", "saved"): return "Kept. The tentative label was removed."
        case ("keep", "held"): return "Approved and saved."
        case ("mine", "saved"): return "Kept as your own words. The tentative label was removed."
        case ("mine", "held"): return "Approved and saved as your own words."
        case ("discard", "saved"): return "The saved note was removed."
        case ("discard", "held"): return "The proposal was rejected."
        default: return "Decision applied."
        }
    }

    static func confirmation(action: String, kind: String) -> String {
        let effect: String
        switch (action, kind) {
        case ("keep", "saved"): effect = "Remove the tentative label and keep this note without claiming you wrote it?"
        case ("keep", "held"): effect = "Approve and save this note without claiming you wrote it?"
        case ("mine", "saved"): effect = "Keep this note as your own words and remove its tentative label?"
        case ("mine", "held"): effect = "Approve and save this note as your own words?"
        case ("discard", "saved"): effect = "Remove this saved note?"
        case ("discard", "held"): effect = "Reject this proposal?"
        default: return "Review this decision."
        }
        return action == "keep" ? effect : effect + " You will be asked to authenticate."
    }

    static func searchVisibility(_ value: String) -> String {
        value == "not_checked" ? "Search status was not checked." : "Search status: \(value.replacingOccurrences(of: "_", with: " "))."
    }
}

struct ReviewSelectionState {
    private(set) var generation = 0
    private(set) var selectionGeneration = 0
    private(set) var rows: [ReviewRow] = []
    private(set) var selectedID: String?

    mutating func beginRefresh() -> Int {
        generation += 1; selectionGeneration += 1; rows = []; selectedID = nil; return generation
    }
    mutating func acceptQueue(_ rows: [ReviewRow], generation: Int) -> Bool {
        guard generation == self.generation else { return false }
        self.rows = rows; return true
    }
    mutating func beginSelection(_ row: ReviewRow) -> (queue: Int, selection: Int)? {
        guard rows.contains(row) else { return nil }
        selectionGeneration += 1; selectedID = row.id; return (generation, selectionGeneration)
    }
    func acceptsPreview(_ preview: ReviewPreview, row: ReviewRow, queue: Int, selection: Int) -> Bool {
        queue == generation && selection == selectionGeneration && selectedID == row.id && rows.contains(row) && preview.id == row.id && preview.kind == row.kind
    }
}
