package wayne_test

import (
	"context"
	"fmt"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type weatherInput struct {
	City string `json:"city" desc:"City name"`
}

func Example() {
	weather := tool.New("weather", "Current weather for a city.",
		func(_ context.Context, in weatherInput) (string, error) {
			return "31°C and sunny in " + in.City, nil
		}, tool.ReadOnly())
	tools, _ := tool.NewRegistry(weather)

	// A scripted model keeps the example offline. Swap in
	// anthropic.New(anthropic.Config{}) to talk to Claude.
	model := scripted.New(
		scripted.Call(scripted.Use("call_1", "weather", weatherInput{City: "Bengaluru"})),
		scripted.Say("It's 31°C and sunny in Bengaluru."),
	)

	engine, _ := wayne.New(wayne.Config{
		Model:  model,
		Tools:  tools,
		Budget: wayne.Budget{MaxSteps: 10},
	})
	res, err := engine.Run(context.Background(), "What's the weather in Bengaluru?")
	if err != nil {
		panic(err)
	}
	fmt.Println(res.Status, res.Steps, res.ToolCalls)
	fmt.Println(res.Output)
	// Output:
	// done 2 1
	// It's 31°C and sunny in Bengaluru.
}
