namespace HelloWorld;

internal sealed class ResultBox
{
    public int Sum { get; set; }
    public int Product { get; set; }
    public string Label { get; set; } = "";
}

internal static class Program
{
    private static int Main(string[] args)
    {
        if (args.Length > 0 && args[0] == "throw")
        {
            ThrowSample();
        }

        var box = Compute(6, 7);
        Console.WriteLine($"DOTNET_RESULT sum={box.Sum} product={box.Product} label={box.Label}");
        return 0;
    }

    private static ResultBox Compute(int a, int b)
    {
        int sum = a + b;
        int product = a * b;
        var box = new ResultBox
        {
            Sum = sum,
            Product = product,
            Label = $"pair-{a}-{b}",
        };
        return box;
    }

    private static void ThrowSample()
    {
        throw new InvalidOperationException("boom from dotnet");
    }
}
