// xUnit Conformance Suite: loads and replays ALL 14 deterministic seed fixtures in
// contracts/conformance/*.json across all 9 canonical topics (Dev Plan §2.7, §8.10, WP-010, WP-150).

using System.Text.Json;
using System.Text.Json.Nodes;
using GuildHall.Core.State.Reducers;
using Xunit;

namespace GuildHall.Core.Tests;

public sealed class ConformanceSuiteTests
{
    private static string LocateConformanceDirectory()
    {
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir is not null)
        {
            var candidate = Path.Combine(dir.FullName, "contracts", "conformance");
            if (Directory.Exists(candidate))
            {
                return candidate;
            }

            dir = dir.Parent;
        }

        throw new DirectoryNotFoundException("Could not locate contracts/conformance directory from test output path.");
    }

    public static IEnumerable<object[]> ConformanceFixtureFiles()
    {
        var root = LocateConformanceDirectory();
        var files = Directory.GetFiles(root, "*.json", SearchOption.TopDirectoryOnly)
            .Where(static f => !Path.GetFileName(f).Equals("schema.json", StringComparison.OrdinalIgnoreCase))
            .OrderBy(static f => Path.GetFileName(f), StringComparer.Ordinal)
            .ToArray();

        foreach (var file in files)
        {
            yield return new object[] { Path.GetFileName(file), file };
        }
    }

    [Fact]
    public void DiscoversAll14ConformanceFixturesAcrossAll9Topics()
    {
        var fixtures = ConformanceFixtureFiles().ToArray();
        Assert.Equal(14, fixtures.Length);

        var observedTopics = new HashSet<string>(StringComparer.Ordinal);
        foreach (var row in fixtures)
        {
            var path = (string)row[1];
            using var doc = JsonDocument.Parse(File.ReadAllText(path));
            var topicKind = doc.RootElement.GetProperty("topic_kind").GetString();
            Assert.False(string.IsNullOrEmpty(topicKind));
            observedTopics.Add(topicKind!);
        }

        var expectedTopics = new[] { "thread", "project", "me", "buildq", "job", "hub", "team", "wall", "signing" };
        foreach (var topic in expectedTopics)
        {
            Assert.Contains(topic, observedTopics);
        }
    }

    [Theory]
    [MemberData(nameof(ConformanceFixtureFiles))]
    public void ReplaysFixtureStepByStepWithExactCanonicalStateMatch(string fixtureName, string fixturePath)
    {
        var raw = File.ReadAllText(fixturePath);
        using var doc = JsonDocument.Parse(raw);
        var root = doc.RootElement;

        var topic = root.GetProperty("topic").GetString()!;
        var kindName = root.GetProperty("topic_kind").GetString()!;
        Assert.True(TopicKindParser.TryParseKindName(kindName, out var topicKind), $"Unknown topic_kind '{kindName}' in {fixtureName}");

        var state = StreamReducerDispatcher.CreateInitialState(topicKind, topic);
        var frames = root.GetProperty("frames");
        Assert.True(frames.GetArrayLength() > 0, $"Fixture {fixtureName} has no frames.");

        foreach (var stepEl in frames.EnumerateArray())
        {
            var stepNo = stepEl.GetProperty("step").GetInt32();
            var comment = stepEl.TryGetProperty("comment", out var c) ? c.GetString() : string.Empty;
            var frameJson = stepEl.GetProperty("frame").GetRawText();
            var expectJson = stepEl.GetProperty("expect_state").GetRawText();

            // Capture snapshot of prior state to assert pure immutability.
            var beforeJson = CanonicalStateJson.SerializeState(state);

            var frame = CanonicalStateJson.ParseServerFrameJson(frameJson);
            var next = StreamReducerDispatcher.Reduce(state, frame);

            // Immutability check: previous state must be byte-identical after Reduce.
            var beforeAfterReduce = CanonicalStateJson.SerializeState(state);
            Assert.Equal(beforeJson, beforeAfterReduce);

            var actualCanonical = CanonicalStateJson.SerializeState(next);
            var expectCanonical = CanonicalStateJson.NormalizeJson(expectJson);

            Assert.True(
                JsonDeepEquals(actualCanonical, expectCanonical, out var diff),
                $"Conformance mismatch in {fixtureName} step {stepNo} ({comment}): {diff}\nExpected: {expectCanonical}\nActual:   {actualCanonical}");

            state = next;
        }
    }

    [Fact]
    public void InboxAndBoardProjectionsMatchCanonicalMeAndProjectFixtures()
    {
        var root = LocateConformanceDirectory();

        // Project -> BoardReducer projection
        var projectFixture = Path.Combine(root, "10_project_updates.json");
        using (var doc = JsonDocument.Parse(File.ReadAllText(projectFixture)))
        {
            var topic = doc.RootElement.GetProperty("topic").GetString()!;
            var projectState = ProjectState.Initial(topic);
            BoardState? board = null;
            foreach (var step in doc.RootElement.GetProperty("frames").EnumerateArray())
            {
                var frame = CanonicalStateJson.ParseServerFrameJson(step.GetProperty("frame").GetRawText());
                (projectState, board) = BoardReducer.Reduce(projectState, frame);
            }

            Assert.NotNull(board);
            Assert.True(projectState.HasSnapshot);
            Assert.Equal(projectState.Project?.Id ?? string.Empty, board!.ProjectId);
        }

        // Me -> InboxReducer projection
        var meFixture = Path.Combine(root, "11_me_notifications_signing_card.json");
        using (var doc = JsonDocument.Parse(File.ReadAllText(meFixture)))
        {
            var meState = MeState.Initial();
            InboxState? inbox = null;
            foreach (var step in doc.RootElement.GetProperty("frames").EnumerateArray())
            {
                var frame = CanonicalStateJson.ParseServerFrameJson(step.GetProperty("frame").GetRawText());
                (meState, inbox) = InboxReducer.Reduce(meState, frame);
            }

            Assert.NotNull(inbox);
            Assert.True(meState.HasSnapshot);
            Assert.Equal(meState.Unread, inbox!.UnreadCount);
        }
    }

    private static bool JsonDeepEquals(string actualJson, string expectedJson, out string? diff)
    {
        var actualNode = JsonNode.Parse(actualJson);
        var expectNode = JsonNode.Parse(expectedJson);
        return CompareNodes("$", actualNode, expectNode, out diff);
    }

    private static bool CompareNodes(string path, JsonNode? actual, JsonNode? expected, out string? diff)
    {
        if (actual is null && expected is null)
        {
            diff = null;
            return true;
        }

        if (actual is null || expected is null)
        {
            diff = $"Null mismatch at {path}: expected={expected?.ToJsonString() ?? "null"}, actual={actual?.ToJsonString() ?? "null"}";
            return false;
        }

        if (actual is JsonObject aObj && expected is JsonObject eObj)
        {
            var aKeys = aObj.Select(static kv => kv.Key).OrderBy(static k => k, StringComparer.Ordinal).ToArray();
            var eKeys = eObj.Select(static kv => kv.Key).OrderBy(static k => k, StringComparer.Ordinal).ToArray();
            if (!aKeys.SequenceEqual(eKeys, StringComparer.Ordinal))
            {
                var missing = eKeys.Except(aKeys, StringComparer.Ordinal);
                var extra = aKeys.Except(eKeys, StringComparer.Ordinal);
                diff = $"Key mismatch at {path}: missing=[{string.Join(", ", missing)}], extra=[{string.Join(", ", extra)}]";
                return false;
            }

            foreach (var key in eKeys)
            {
                if (!CompareNodes($"{path}.{key}", aObj[key], eObj[key], out diff))
                {
                    return false;
                }
            }

            diff = null;
            return true;
        }

        if (actual is JsonArray aArr && expected is JsonArray eArr)
        {
            if (aArr.Count != eArr.Count)
            {
                diff = $"Array length mismatch at {path}: expected={eArr.Count}, actual={aArr.Count}";
                return false;
            }

            for (var i = 0; i < eArr.Count; i++)
            {
                if (!CompareNodes($"{path}[{i}]", aArr[i], eArr[i], out diff))
                {
                    return false;
                }
            }

            diff = null;
            return true;
        }

        if (actual is JsonValue aVal && expected is JsonValue eVal)
        {
            if (aVal.TryGetValue<double>(out var ad) && eVal.TryGetValue<double>(out var ed))
            {
                if (Math.Abs(ad - ed) < 1e-9)
                {
                    diff = null;
                    return true;
                }
            }

            if (string.Equals(aVal.ToJsonString(), eVal.ToJsonString(), StringComparison.Ordinal))
            {
                diff = null;
                return true;
            }

            diff = $"Value mismatch at {path}: expected={eVal.ToJsonString()}, actual={aVal.ToJsonString()}";
            return false;
        }

        diff = $"Node kind mismatch at {path}: expected={expected.GetType().Name}, actual={actual.GetType().Name}";
        return false;
    }
}
