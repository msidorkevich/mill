subprojects {
    apply(plugin = "java")
    repositories { mavenCentral() }
    dependencies {
        "testImplementation"(platform("org.junit:junit-bom:5.11.4"))
        "testImplementation"("org.junit.jupiter:junit-jupiter")
        "testRuntimeOnly"("org.junit.platform:junit-platform-launcher")
    }
    tasks.withType<Test> { useJUnitPlatform() }
}
project(":app") { dependencies { "implementation"(project(":lib")) } }
