package demo.app;

import demo.lib.Calc;

public class App {
    public static String greet(String name) { return "hello " + name + " " + Calc.add(1, 1); }
}
