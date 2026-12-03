def matches_image:
  ((.metadata.component.purl // "") | split("?")) as $purl
  | .metadata.component.name == $image
    and ($purl[0] | endswith("@" + ($image | split("@")[-1])))
    and (($purl[1] // "" | split("&") | index("arch=" + $arch)) != null);

if .bomFormat != "CycloneDX" or .specVersion != "1.7" or (matches_image | not) then
  error("expected a CycloneDX 1.7 CBOM for " + $image + " (linux/" + $arch + ")")
else
  .
end
| del(.serialNumber, .metadata.timestamp, .vulnerabilities)
| .metadata.properties = ((.metadata.properties // []) + [
    {name: "openbao-operator:platform", value: ("linux/" + $arch)},
    {name: "openbao-operator:cryptoScope", value: "cryptographic material in container image files"}
  ] | sort_by(.name, .value))
# The SPDX SBOM already covers software. Keep all crypto components and their links.
| .components |= ([.[]? | select(.type == "cryptographic-asset")] | sort_by(."bom-ref"))
| [.metadata.component."bom-ref", .components[]."bom-ref"] as $refs
| .dependencies |= ([
    .[]?
    | select(.ref | IN($refs[]))
    | if has("dependsOn") then .dependsOn |= (map(select(IN($refs[]))) | sort) else . end
    | if has("provides") then .provides |= (map(select(IN($refs[]))) | sort) else . end
  ] | sort_by(.ref))
