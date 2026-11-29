import Foundation

/// BG97-02: the manifest names the certificate that signed a package
/// (`signer`, SHA-256 of its DER). A package from another certificate cannot
/// satisfy this app's designated requirement, so it is not offered; a
/// manifest without the field is unknown and still goes through the install
/// check (K-2).
public enum AppUpdateSigner {
    public static func valid(_ signer: String) -> Bool {
        signer.utf8.count == 64 && signer.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
    }

    /// `own` nil: this app's signer could not be read; nothing is filtered.
    public static func split(_ offers: [AppUpdateOffer], own: String?) -> (usable: [AppUpdateOffer], foreign: [AppUpdateOffer]) {
        guard let own else { return (offers, []) }
        var usable: [AppUpdateOffer] = [], foreign: [AppUpdateOffer] = []
        for offer in offers {
            if let signer = offer.manifest.signer, signer != own { foreign.append(offer) } else { usable.append(offer) }
        }
        return (usable, foreign)
    }

    /// One sentence per host whose package was left out.
    public static func foreignNote(_ foreign: [AppUpdateOffer]) -> String {
        foreign.map { offer in
            "「\(offer.hostName)」发布的 build \(offer.manifest.build) 由另一个证书（\(String((offer.manifest.signer ?? "").prefix(12)))）签名，这台 Argo 装不了，没有作为更新提供。"
        }.joined(separator: "\n")
    }
}
