// Extracts canonical proto3 enum wire names (e.g. "DEGRADED_KIND_HUB_UNREACHABLE") from
// Google.Protobuf [OriginalName] attributes generated in GuildHall.Core.Gen.V1.

using System.Collections.Concurrent;
using System.Reflection;
using Google.Protobuf.Reflection;

namespace GuildHall.Core.Core;

/// <summary>
/// Resolves exact proto3 enum names from <see cref="OriginalNameAttribute"/> so C# reducers emit
/// byte-for-byte identical canonical JSON strings to contracts/conformance/*.json.
/// </summary>
public static class ProtoEnumName
{
    private static readonly ConcurrentDictionary<(Type Type, int Value), string> Cache = new();

    public static string Get<TEnum>(TEnum value)
        where TEnum : struct, Enum
    {
        var type = typeof(TEnum);
        var rawInt = Convert.ToInt32(value, System.Globalization.CultureInfo.InvariantCulture);
        return Cache.GetOrAdd((type, rawInt), static key => Resolve(key.Type, key.Value));
    }

    private static string Resolve(Type enumType, int rawValue)
    {
        var memberName = Enum.GetName(enumType, rawValue);
        if (memberName is null)
        {
            return rawValue.ToString(System.Globalization.CultureInfo.InvariantCulture);
        }

        var field = enumType.GetField(memberName, BindingFlags.Public | BindingFlags.Static);
        var attr = field?.GetCustomAttribute<OriginalNameAttribute>();
        return !string.IsNullOrEmpty(attr?.Name) ? attr.Name : memberName;
    }
}
